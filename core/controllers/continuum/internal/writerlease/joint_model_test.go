package writerlease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
	"github.com/openova-io/openova/core/controllers/continuum/internal/observe"
	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The joint model: the real Promoter, Holder and Controller of two
// regions, a witness, a Git server per region with a push mirror, and a model of
// Flux and CNPG in which every running primary confirms one row per tick when
// what it waits for is there.

type appGit struct{ files map[string][]byte }

func jkey(r controller.Repo, p string) string {
	if r.Branch == "" || r.Branch == "main" {
		return p
	}
	return r.Branch + ":" + p
}
func blob(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func (g *appGit) Read(_ context.Context, r controller.Repo, p string) ([]byte, string, bool, error) {
	d, ok := g.files[jkey(r, p)]
	if !ok {
		return nil, "", false, nil
	}
	return slices.Clone(d), blob(d), true, nil
}
func (g *appGit) Write(_ context.Context, r controller.Repo, p string, d []byte, sha, _ string) error {
	cur, ok := g.files[jkey(r, p)]
	have := ""
	if ok {
		have = blob(cur)
	}
	if have != sha {
		return controller.ErrConflict
	}
	g.files[jkey(r, p)] = slices.Clone(d)
	return nil
}

type cutWire struct {
	base http.RoundTripper
	cut  func() bool
}

func (w cutWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.cut() {
		return nil, errors.New("the witness does not answer")
	}
	return w.base.RoundTrip(r)
}

// inProcess answers a request without a socket.
type inProcess struct{ h http.Handler }

func (p inProcess) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type jdb struct {
	running        bool
	applied        regionfile.TransitionFields
	hist           []regionfile.TransitionFields
	at, lag        int
	log            []int
	dem, last      string
	diverged, wait int
}

type jtally struct {
	dual, lostLive, lostDown, lostPinned, unsaid, stuck, longWait, orders int
	first                                                                 map[string]string
}

type jw struct {
	heal int // ticks after everything is back
	*fleet
	rnd            *rand.Rand
	crAuto, person bool
	maxLag         int
	app            map[string]*appGit
	db             map[string]*jdb
	ctl            map[string]*controller.Controller
	dyn            map[string]dynamic.Interface
	wcut           map[string]bool
	skew           map[string]time.Duration
	n, row, toks   int
	newest         string
	tokLog         map[string][]int
	author         map[int]string
	pinnedRow      map[int]bool
	at             map[int]int
	downAt         map[string][]int
	unsaid         map[string]int
	lostFrom       map[string]int
	trace          bool
	sum            *jtally
	name           string
	evs            []string
	hits           map[string]bool
}

func other(r string) string {
	if r == "fsn" {
		return "hel"
	}
	return "fsn"
}

func (w *jw) note(kind, f string, a ...any) {
	if w.hits[kind] {
		return
	}
	w.hits[kind] = true
	if w.sum.first[kind] == "" {
		w.sum.first[kind] = fmt.Sprintf("%s tick %d: %s | %s", w.name, w.n, fmt.Sprintf(f, a...), strings.Join(w.evs, "; "))
	}
}

func jcr(desired string, auto bool) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "dr.openova.io/v1", "kind": "Continuum",
		"metadata": map[string]interface{}{"name": "dr-wp", "namespace": "acme"},
		"spec": map[string]interface{}{"applicationRef": "acme/wp", "desiredPrimaryRegion": desired,
			"regions": []interface{}{"fsn", "hel"},
			"transition": map[string]interface{}{"repo": map[string]interface{}{"owner": "acme", "name": "catalyst-tenant", "branch": "main"},
				"app": "wp", "stateful": true, "autoPromoteOnRegionLoss": auto}},
	}}
}

func jfile(self, primary, desired string, auto bool) []byte {
	hr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease", "metadata": map[string]interface{}{"name": "wp", "namespace": "acme"},
		"spec": map[string]interface{}{"values": map[string]interface{}{"openova": map[string]interface{}{"topology": map[string]interface{}{
			"mode": "active-hot-standby", "self": self, "primary": primary, "peers": []interface{}{other(self)}}}}}}}
	b, err := regionfile.Marshal([]*unstructured.Unstructured{hr, jcr(desired, auto)})
	if err != nil {
		panic(err)
	}
	return b
}

func (w *jw) fields(on, r string) regionfile.TransitionFields {
	objs, _ := regionfile.Parse(w.app[on].files[regionfile.AppPath(r, "wp")])
	f, _, _ := regionfile.ReadTransitionFields(objs)
	return f
}

func newJoint(t *testing.T, name string, auto, crAuto bool, dbIn string, maxLag int, seed int64, sum *jtally) *jw {
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // a fixed list of test cases, no secret
	w := &jw{heal: 260, fleet: newFleet(t, auto, "fsn", "hel"), rnd: rnd, crAuto: crAuto, person: !auto, maxLag: maxLag, app: map[string]*appGit{}, db: map[string]*jdb{},
		ctl: map[string]*controller.Controller{}, dyn: map[string]dynamic.Interface{}, wcut: map[string]bool{}, skew: map[string]time.Duration{}, tokLog: map[string][]int{},
		author: map[int]string{}, pinnedRow: map[int]bool{}, at: map[int]int{}, downAt: map[string][]int{}, unsaid: map[string]int{}, lostFrom: map[string]int{}, sum: sum, name: name, hits: map[string]bool{}}
	for _, r := range w.regions {
		w.app[r] = &appGit{files: map[string][]byte{}}
		for _, s := range w.regions {
			w.app[r].files[regionfile.AppPath(s, "wp")] = jfile(s, dbIn, dbIn, crAuto)
		}
		w.db[r] = &jdb{running: r == dbIn}
		w.db[r].applied = w.fields(r, r)
		scheme := runtime.NewScheme()
		w.dyn[r] = dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			controller.ContinuumGVR: "ContinuumList", observe.ApplicationGVR: "ApplicationList"}, jcr(dbIn, crAuto))
		w.start(r)
	}
	return w
}

// start is a new process in region r: nothing of the former one is remembered.
func (w *jw) start(r string) {
	old := w.p[r]
	now := func() time.Time { return w.clk.Now().Add(w.skew[r]) }
	cl := old.Holder.Client
	if _, ok := cl.HTTP.Transport.(cutWire); !ok {
		cl.HTTP = &http.Client{Transport: cutWire{inProcess{w.w}, func() bool { return w.wcut[r] }}}
	}
	p := &Promoter{Self: r, Default: "fsn", Regions: w.regions, FQDN: fqdn, Repo: regionRepo, Git: old.Git, Reachable: old.Reachable, Auto: old.Auto,
		RegionLoss: old.RegionLoss, Now: now, Log: old.Log, Holder: &Holder{Client: cl, Slot: old.Holder.Slot, Region: r, TTL: old.Holder.TTL, Now: now}}
	w.p[r] = p
	c := &controller.Controller{Dyn: w.dyn[r], Store: Fence{Store: w.app[r], Holds: p.Holder.Holds}, Local: jlocal{w, r}, Peers: jpeers{w, r}, Region: r, Regions: w.regions, GitRegion: "fsn", Now: now, Log: old.Log}
	wireIt(c, p)
	w.ctl[r] = c
}

type jlocal struct {
	w *jw
	r string
}
type jpeers struct {
	w *jw
	r string
}

func (l jlocal) Observe(_ context.Context, ts []observe.Target) map[string]transition.MemberStatus {
	out := map[string]transition.MemberStatus{}
	for _, t := range ts {
		out[t.Key()] = l.w.status(l.r)
	}
	return out
}
func (p jpeers) Fetch(ctx context.Context, r string, ts []observe.Target) (map[string]transition.MemberStatus, *transition.RebootStatus, error) {
	if !p.w.reachable(p.r, r) {
		return nil, nil, errors.New("no answer")
	}
	return jlocal{p.w, r}.Observe(ctx, ts), nil, nil
}

func prefix(a, b []int) bool { return len(a) <= len(b) && slices.Equal(a, b[:len(a)]) }

// follows: the standby in o streams from the writer in r.
func (w *jw) follows(r string) bool {
	o := other(r)
	return w.reachable(r, o) && !w.db[o].running && w.db[o].applied.Primary == r && prefix(w.db[o].log, w.db[r].log)
}

func (w *jw) status(r string) transition.MemberStatus {
	d := w.db[r]
	run := transition.False
	var st *transition.StandbyStream
	if d.running {
		run = transition.True
		st = &transition.StandbyStream{Peer: "db-" + other(r), Streams: transition.False, Pinned: d.applied.PeerStandby}
		if w.follows(r) {
			st.Streams = transition.True
		}
	}
	return transition.MemberStatus{Observed: true, AppliedPrimary: d.applied.Primary, ReleaseReady: true, DB: transition.DBStatus{Found: true, Cluster: "db-" + r, Primary: d.applied.Primary == r,
		Ready: true, DemotionToken: d.dem, LastPromotionToken: d.last, RunningPrimary: run, PeerRule: true, Standby: st}}
}

func (w *jw) holder() string {
	for _, r := range w.regions {
		if !w.down[r] && w.p[r].Holder.Holds() {
			return r
		}
	}
	return ""
}

func (w *jw) condition(r, typ string) bool {
	cr, err := w.dyn[r].Resource(controller.ContinuumGVR).Namespace("acme").Get(context.Background(), "dr-wp", metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	conds, _, _ := unstructured.NestedSlice(cr.Object, "status", "conditions")
	for _, x := range conds {
		if m := x.(map[string]interface{}); m["type"] == typ {
			return m["status"] == "True"
		}
	}
	return false
}

func (w *jw) message(r string) string {
	cr, err := w.dyn[r].Resource(controller.ContinuumGVR).Namespace("acme").Get(context.Background(), "dr-wp", metav1.GetOptions{})
	if err != nil {
		panic(err)
	}
	m, _, _ := unstructured.NestedString(cr.Object, "status", "transition", "message")
	return m
}

func (w *jw) tick() {
	w.n++
	w.clk.Add(10 * time.Second)
	if w.n%2 == 0 {
		w.step() // fails the test when two regions hold the lease
		if w.person {
			w.aPerson()
		}
	}
	for _, i := range w.rnd.Perm(2) {
		if r := w.regions[i]; !w.down[r] {
			_ = w.ctl[r].Reconcile(context.Background())
		}
	}
	if h := w.holder(); h != "" && w.reachable(h, other(h)) {
		w.mirror(h, other(h))
		for k, v := range w.app[h].files {
			w.app[other(h)].files[k] = v
		}
	}
	confirmed := 0
	for _, r := range w.regions {
		d := w.db[r]
		if w.down[r] {
			continue
		}
		d.hist = append(d.hist, w.fields(r, r))
		if w.maxLag > 0 && w.rnd.Intn(4) == 0 {
			d.lag = w.rnd.Intn(w.maxLag + 1)
		}
		d.at = max(d.at, len(d.hist)-1-d.lag)
		d.applied = d.hist[d.at]
		want := d.applied.Primary == r
		switch {
		case d.running && !want:
			w.toks++
			d.running, d.dem = false, fmt.Sprintf("tok-%s-%d", r, w.toks)
			w.newest = d.dem
			w.tokLog[d.dem] = slices.Clone(d.log)
		case !d.running && want:
			if tok := d.applied.PromotionToken; tok != "" {
				if tok != w.newest || !w.reachable(r, other(r)) && !prefix(w.tokLog[tok], d.log) {
					break
				}
				d.log = slices.Clone(w.tokLog[tok])
			}
			d.running, d.last, d.dem, w.newest = true, d.applied.PromotionToken, "", ""
		}
	}
	for _, r := range w.regions {
		d, o := w.db[r], w.db[other(r)]
		if w.down[r] || !d.running {
			d.wait = 0
			continue
		}
		f, pinned := w.follows(r), d.applied.PeerStandby
		if f && !pinned {
			o.log = slices.Clone(d.log) // asynchronous: all but this tick's row
		}
		if pinned && !f {
			if d.wait++; d.wait > 30+12+w.maxLag && w.holder() == r {
				w.sum.longWait++
				w.note("longWait", "writes in %s wait for %d ticks although it holds the lease", r, d.wait)
			}
			continue
		}
		d.wait = 0
		confirmed++
		w.row++
		w.author[w.row], w.pinnedRow[w.row], w.at[w.row] = r, pinned, w.n
		d.log = append(slices.Clone(d.log), w.row)
		if f && pinned {
			o.log = slices.Clone(d.log)
		}
		if !pinned && !w.condition(r, "RegionLossUnprotected") {
			if w.unsaid[r]++; w.unsaid[r] > 1 {
				w.sum.unsaid++
				w.note("unsaid", "a row confirmed in %s alone and no condition says so", r)
			}
		} else {
			w.unsaid[r] = 0
		}
	}
	if confirmed > 1 {
		w.sum.dual++
		w.note("dual", "both regions confirm writes; lease at %q; files fsn=%+v hel=%+v", w.holder(), w.fields("fsn", "fsn"), w.fields("hel", "hel"))
	}
	// A former writer with rows of its own is cloned anew by a person.
	for _, r := range w.regions {
		d, o := w.db[r], w.db[other(r)]
		if !d.running && o.running && d.applied.Primary == other(r) && w.reachable(r, other(r)) && !prefix(d.log, o.log) {
			if d.diverged++; d.diverged > 12 {
				d.log, d.diverged = slices.Clone(o.log), 0
			}
		} else {
			d.diverged = 0
		}
	}
	if w.trace {
		fmt.Printf("%d lease=%q cut=%v down=%v", w.n, w.holder(), w.cut, w.down)
		for _, r := range w.regions {
			fmt.Printf(" | %s run=%t applied=%+v wait=%d rows=%d unprot=%t", r, w.db[r].running, w.db[r].applied, w.db[r].wait, len(w.db[r].log), w.condition(r, "RegionLossUnprotected"))
		}
		fmt.Println()
	}
}

// aPerson does what the log line tells him: after 8 minutes he commits the value
// that names the surviving region on its own Git server.
func (w *jw) aPerson() {
	for _, r := range w.regions {
		o := other(r)
		if w.down[r] || w.reachable(r, o) {
			w.lostFrom[r] = 0
			continue
		}
		w.lostFrom[r]++
		told := strings.Contains(w.logs[r].String(), "commit the writer value naming")
		if w.lostFrom[r] == 24 && told {
			w.git[r].Put(regionRepo, ValuePath(fqdn), RenderValue(Value{Region: r}))
			w.evs = append(w.evs, fmt.Sprintf("%d a person names %s the writer on its own Git", w.n, r))
		}
	}
}

func (w *jw) ev(f string, a ...any) {
	w.evs = append(w.evs, fmt.Sprintf("%d ", w.n)+fmt.Sprintf(f, a...))
}

func (w *jw) moveWriter(to string) bool {
	h := w.holder()
	if h == "" {
		return false
	}
	w.git[h].Put(regionRepo, ValuePath(fqdn), RenderValue(Value{Region: to}))
	w.ev("writer value := %s (on %s)", to, h)
	return true
}

func (w *jw) desire(to string) bool {
	h := w.holder()
	if h == "" {
		return false
	}
	for _, s := range w.regions {
		k := regionfile.AppPath(s, "wp")
		objs, _ := regionfile.Parse(w.app[h].files[k])
		for _, o := range objs {
			if o.GetKind() == "Continuum" {
				_ = unstructured.SetNestedField(o.Object, to, "spec", "desiredPrimaryRegion")
			}
		}
		b, err := regionfile.Marshal(objs)
		if err != nil {
			panic(err)
		}
		w.app[h].files[k] = b
	}
	w.ev("Primary := %s (on %s)", to, h)
	return true
}

func (w *jw) cutLink(on bool) {
	w.cut[[2]string{"fsn", "hel"}] = on
	w.ev("link cut=%t", on)
}
func (w *jw) setDown(r string, on bool) {
	w.down[r] = on
	if on {
		w.downAt[r] = append(w.downAt[r], w.n)
	}
	w.ev("%s down=%t", r, on)
}

func (w *jw) run(ticks int) {
	for range ticks {
		w.tick()
	}
}

// settled: one region runs the database, it waits for the other one, which has
// every row, and both Git servers say the same.
func (w *jw) settled() bool {
	for _, r := range w.regions {
		if w.db[r].running && !w.db[other(r)].running && w.db[r].applied.PeerStandby && w.follows(r) && w.holder() != "" {
			return maps.EqualFunc(w.app["fsn"].files, w.app["hel"].files, func(a, b []byte) bool { return bytes.Equal(a, b) })
		}
	}
	return false
}

// finish: everything heals, half an hour and more passes, then the books are read.
func (w *jw) finish(want string) {
	w.cutLink(false)
	for _, r := range w.regions {
		if w.down[r] {
			w.setDown(r, false)
		}
		w.wcut[r] = false
	}
	w.run(20)
	if want != "" {
		w.desire(want)
	}
	for i, quiet := 0, 0; i < w.heal && (w.heal > 100 || quiet < 12); i++ {
		w.tick()
		if quiet++; !w.settled() {
			quiet = 0
		}
	}
	w.sum.orders++
	var in []string
	for _, r := range w.regions {
		if w.db[r].running {
			in = append(in, r)
		}
	}
	if len(in) != 1 || want != "" && in[0] != want {
		w.sum.stuck++
		w.note("stuck", "runs in %v, wanted %q, lease %q: %s", in, want, w.holder(), w.message("fsn"))
		return
	}
	have := map[int]bool{}
	for _, id := range w.db[in[0]].log {
		have[id] = true
	}
	for id := 1; id <= w.row; id++ {
		if have[id] {
			continue
		}
		a, wasDown := w.author[id], false
		for _, d := range w.downAt[a] {
			wasDown = wasDown || d >= w.at[id]
		}
		switch {
		case w.pinnedRow[id]:
			w.sum.lostPinned++
			w.note("lostPinned", "row %d of tick %d, confirmed in both regions, is gone", id, w.at[id])
		case wasDown:
			w.sum.lostDown++
		default:
			w.sum.lostLive++
			w.note("lostLive", "row %d confirmed in %s at tick %d is gone; %s was never down after it", id, a, w.at[id], a)
		}
	}
}

func (s *jtally) String() string {
	out := fmt.Sprintf("orders=%d dualTicks=%d lostLive=%d lostDown=%d lostPinned=%d unsaid=%d stuck=%d longWait=%d", s.orders, s.dual, s.lostLive, s.lostDown, s.lostPinned, s.unsaid, s.stuck, s.longWait)
	for _, k := range []string{"dual", "lostLive", "lostPinned", "unsaid", "stuck", "longWait"} {
		if s.first[k] != "" {
			out += "\n    first " + k + ": " + s.first[k]
		}
	}
	return out
}

func newTally() *jtally { return &jtally{first: map[string]string{}} }

// boot runs until the lease is held and the standby is caught up.
func (w *jw) boot() { w.run(20) }

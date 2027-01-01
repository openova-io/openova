package writerlease

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

const fqdn = "t1.omani.works"

var regionRepo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}

// unavailable is the Git server of a region that does not answer.
type unavailable struct{}

func (unavailable) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, gitwrite.ErrUnavailable
}

func (unavailable) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", gitwrite.ErrUnavailable
}

func (unavailable) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, gitwrite.ErrUnavailable
}

// hooked is a region's Git server whose reads and commits can run a function
// first; a commit function that returns an error fails that commit.
type hooked struct {
	*fake.Writer
	onRead   func()
	onCommit func() error
}

func (h *hooked) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	if h.onRead != nil {
		h.onRead()
	}
	return h.Writer.Read(ctx, s, r, path)
}

func (h *hooked) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if h.onCommit != nil {
		if err := h.onCommit(); err != nil {
			return gitwrite.Result{}, err
		}
	}
	return h.Writer.Commit(ctx, c)
}

// failOnce is a commit function that fails the first commit with err.
func failOnce(err error) func() error {
	done := false
	return func() error {
		if done {
			return nil
		}
		done = true
		return err
	}
}

// fleet is a Sovereign of regions, each with its own Git server and Continuum,
// sharing one witness Worker.
type fleet struct {
	t       *testing.T
	clk     *clock
	w       *worker
	regions []string
	git     map[string]*fake.Writer
	hook    map[string]*hooked
	p       map[string]*Promoter
	logs    map[string]*bytes.Buffer
	down    map[string]bool
	// paused regions run no step while their Git server still answers.
	paused map[string]bool
	cut    map[[2]string]bool
}

func newFleet(t *testing.T, auto bool, regions ...string) *fleet {
	t.Helper()
	f := &fleet{t: t, clk: newClock(), regions: regions, git: map[string]*fake.Writer{}, hook: map[string]*hooked{},
		p: map[string]*Promoter{}, logs: map[string]*bytes.Buffer{}, down: map[string]bool{}, paused: map[string]bool{},
		cut: map[[2]string]bool{}}
	f.w = newWorker(f.clk.Now)
	srv := httptest.NewServer(f.w)
	t.Cleanup(srv.Close)
	for _, r := range regions {
		g := fake.New()
		t.Cleanup(g.Close)
		f.git[r] = g
		f.hook[r] = &hooked{Writer: g}
	}
	for _, r := range regions {
		self := r
		buf := &bytes.Buffer{}
		f.logs[r] = buf
		f.p[r] = &Promoter{
			Self: self, Default: regions[0], Regions: regions, FQDN: fqdn, Repo: regionRepo,
			Git: func(target string) gitwrite.Writer {
				if !f.reachable(self, target) {
					return unavailable{}
				}
				return f.hook[target]
			},
			Holder:     &Holder{Client: testClient(srv), Slot: fqdn + "/writer", Region: self, TTL: 60 * time.Second, Now: f.clk.Now},
			Reachable:  func(_ context.Context, target string) bool { return f.reachable(self, target) },
			Auto:       auto,
			RegionLoss: 5 * time.Minute,
			Now:        f.clk.Now,
			Log:        slog.New(slog.NewTextHandler(buf, nil)),
		}
	}
	return f
}

func (f *fleet) reachable(from, to string) bool {
	if from == to {
		return !f.down[to]
	}
	return !f.down[to] && !f.down[from] && !f.cut[[2]string{from, to}] && !f.cut[[2]string{to, from}]
}

// step runs one pass of every region that is up, then checks that at most one
// region acts as writer.
func (f *fleet) step() {
	f.t.Helper()
	for _, r := range f.regions {
		if f.down[r] || f.paused[r] {
			continue
		}
		_ = f.p[r].Step(context.Background())
	}
	var holders []string
	for _, r := range f.regions {
		if f.p[r].Holder.Holds() {
			holders = append(holders, r)
		}
	}
	if len(holders) > 1 {
		f.t.Fatalf("%v act as writer at once", holders)
	}
}

// run steps every 20 s for d.
func (f *fleet) run(d time.Duration) {
	f.t.Helper()
	for end := f.clk.Now().Add(d); f.clk.Now().Before(end); {
		f.clk.Add(20 * time.Second)
		f.step()
	}
}

// mirror copies the writer value and the renders from one region's Git server
// to another's, as the push mirror does.
func (f *fleet) mirror(from, to string) {
	f.t.Helper()
	paths := []string{ValuePath(fqdn)}
	for _, r := range f.regions {
		paths = append(paths, RenderedPath(fqdn, r))
	}
	for _, p := range paths {
		data, _, err := f.git[from].Read(context.Background(), gitwrite.ContinuumFleet(fqdn), regionRepo, p)
		if err != nil {
			continue
		}
		f.git[to].Put(regionRepo, p, data)
	}
}

func (f *fleet) value(region string) Value {
	f.t.Helper()
	data, _, err := f.git[region].Read(context.Background(), gitwrite.ContinuumFleet(fqdn), regionRepo, ValuePath(fqdn))
	if err != nil {
		f.t.Fatalf("read the value on %s: %v", region, err)
	}
	v, err := ParseValue(data)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *fleet) rendered(on, region string) string {
	f.t.Helper()
	data, _, err := f.git[on].Read(context.Background(), gitwrite.ContinuumFleet(fqdn), regionRepo, RenderedPath(fqdn, region))
	if err != nil {
		f.t.Fatalf("read the render of %s on %s: %v", region, on, err)
	}
	return renderedWriter(data)
}

func (f *fleet) lease() Lease { return f.w.slots[fqdn+"/writer"] }

func (f *fleet) commits(region string) []fake.Commit { return f.git[region].Commits() }

// putsBy counts the lease requests region sent to the witness from the n-th
// on, granted or refused.
func (f *fleet) putsBy(region string, n int) int {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	c := 0
	for _, p := range f.w.puts[n:] {
		if strings.HasPrefix(p, region+" ") {
			c++
		}
	}
	return c
}

func (f *fleet) putCount() int {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	return len(f.w.puts)
}

// bootFsn runs the first boot: fsn, the default writer, takes the lease and
// renders the value; the push mirror carries it to hel.
func bootFsn(t *testing.T, auto bool) *fleet {
	t.Helper()
	f := newFleet(t, auto, "fsn", "hel")
	f.step()
	f.mirror("fsn", "hel")
	return f
}

func TestPromoterFirstBoot(t *testing.T) {
	f := bootFsn(t, false)
	c := f.commits("fsn")
	if len(c) != 1 {
		t.Fatalf("fsn made %d commits on first boot, want 1", len(c))
	}
	wantPaths := ValuePath(fqdn) + " " + RenderedPath(fqdn, "fsn") + " " + RenderedPath(fqdn, "hel")
	if strings.Join(c[0].Paths, " ") != wantPaths || !strings.HasPrefix(c[0].Message, "continuum: render the writer value (writer fsn)") {
		t.Fatalf("first-boot commit %q paths %v, want the value and both renders", c[0].Message, c[0].Paths)
	}
	if v := f.value("fsn"); v != (Value{Region: "fsn"}) {
		t.Fatalf("value %+v, want region fsn", v)
	}
	if f.rendered("fsn", "hel") != "fsn" || f.rendered("fsn", "fsn") != "fsn" {
		t.Fatal("renders do not name fsn")
	}
	if l := f.lease(); l.Holder != "fsn" || l.Generation != 1 {
		t.Fatalf("lease %+v, want fsn at generation 1", l)
	}
	if len(f.commits("hel")) != 0 || f.p["hel"].Holder.Holds() {
		t.Fatal("hel wrote or holds on first boot")
	}
	f.run(5 * time.Minute)
	if len(f.commits("fsn")) != 1 || !f.p["fsn"].Holder.Holds() || f.lease().Generation != 16 {
		t.Fatalf("steady state: %d commits, holds=%v, lease %+v; want 1 commit and 15 renewals", len(f.commits("fsn")), f.p["fsn"].Holder.Holds(), f.lease())
	}
	if f.p["fsn"].PromotedFrom() != "" {
		t.Fatal("first boot reports a promotion")
	}
}

// A survivor never takes the lease while the writer still renews it, however
// long the survivor cannot reach the writer.
func TestPromoterPartitionMakesNoSecondWriter(t *testing.T) {
	f := bootFsn(t, true)
	f.cut[[2]string{"fsn", "hel"}] = true
	f.run(10 * time.Minute)
	if l := f.lease(); l.Holder != "fsn" {
		t.Fatalf("lease %+v, want fsn still holding", l)
	}
	if len(f.commits("hel")) != 0 || f.p["hel"].Holder.Holds() {
		t.Fatal("hel acted as writer during a partition")
	}
}

// Auto promotion: after RegionLoss with the lease expired, the survivor takes
// the lease and makes the promotion in one commit on its own Git server.
func TestPromoterAutoPromotion(t *testing.T) {
	f := bootFsn(t, true)
	f.down["fsn"] = true
	f.run(4 * time.Minute)
	if len(f.commits("hel")) != 0 || f.p["hel"].Holder.Holds() {
		t.Fatal("hel promoted itself before RegionLoss")
	}
	f.run(80 * time.Second)
	c := f.commits("hel")
	if len(c) != 1 {
		t.Fatalf("hel made %d commits, want the one promotion commit", len(c))
	}
	if !strings.HasPrefix(c[0].Message, "continuum: writer region hel, promoted from fsn") || len(c[0].Paths) != 3 {
		t.Fatalf("promotion commit %q paths %v", c[0].Message, c[0].Paths)
	}
	if v := f.value("hel"); v != (Value{Region: "hel", PromotedFrom: "fsn"}) {
		t.Fatalf("value %+v, want hel promoted from fsn", v)
	}
	if f.rendered("hel", "hel") != "hel" || f.rendered("hel", "fsn") != "hel" {
		t.Fatal("renders on hel do not name hel")
	}
	if l := f.lease(); l.Holder != "hel" {
		t.Fatalf("lease %+v, want hel", l)
	}
	if f.p["hel"].PromotedFrom() != "fsn" {
		t.Fatalf("PromotedFrom = %q, want fsn", f.p["hel"].PromotedFrom())
	}
	if !strings.Contains(f.logs["hel"].String(), "this region took the writer lease") {
		t.Fatal("the promotion is not logged")
	}

	// The lost region comes back stale: it follows the lease holder's value,
	// and the writer clears promotedFrom.
	f.down["fsn"] = false
	f.run(time.Minute)
	if len(f.commits("fsn")) != 1 || f.p["fsn"].Holder.Holds() {
		t.Fatal("the returning region acted as writer")
	}
	if v := f.value("hel"); v != (Value{Region: "hel"}) {
		t.Fatalf("value %+v after fsn is back, want promotedFrom cleared", v)
	}
	if f.p["hel"].PromotedFrom() != "" {
		t.Fatalf("PromotedFrom = %q after fsn is back, want empty", f.p["hel"].PromotedFrom())
	}
	if l := f.lease(); l.Holder != "hel" {
		t.Fatalf("lease %+v, want hel", l)
	}
}

// A Sovereign whose default writer never took the lease is not promoted.
func TestPromoterFirstBootGuard(t *testing.T) {
	f := newFleet(t, true, "fsn", "hel")
	f.down["fsn"] = true
	f.run(10 * time.Minute)
	if _, ok := f.w.slots[fqdn+"/writer"]; ok || len(f.commits("hel")) != 0 {
		t.Fatal("hel took a lease that was never held")
	}
}

// Without auto promotion the survivor reports the loss once; the
// sovereign-admin's commit of the value on the survivor's Git server is the
// promotion, and the survivor acts once it holds the lease.
func TestPromoterManualPromotion(t *testing.T) {
	f := bootFsn(t, false)
	if !f.p["fsn"].Leads() || f.p["hel"].Leads() {
		t.Fatal("only fsn, which holds the lease and is named by the value, leads")
	}
	f.down["fsn"] = true
	f.run(10 * time.Minute)
	if f.p["fsn"].Leads() || f.p["hel"].Leads() {
		t.Fatal("no region leads while fsn is lost and hel is not promoted")
	}
	if len(f.commits("hel")) != 0 || f.p["hel"].Holder.Holds() {
		t.Fatal("hel promoted itself without auto promotion")
	}
	if n := strings.Count(f.logs["hel"].String(), "the writer region is lost; to promote this region"); n != 1 {
		t.Fatalf("loss reported %d times, want once", n)
	}
	if !strings.Contains(f.logs["hel"].String(), "value=\"region: hel\"") {
		t.Fatalf("the report does not name the value to commit:\n%s", f.logs["hel"].String())
	}
	f.git["hel"].Put(regionRepo, ValuePath(fqdn), []byte("region: hel\n"))
	f.run(20 * time.Second)
	if l := f.lease(); l.Holder != "hel" {
		t.Fatalf("lease %+v, want hel after the admin's commit", l)
	}
	c := f.commits("hel")
	if len(c) != 1 || !strings.HasPrefix(c[0].Message, "continuum: writer region hel, promoted from fsn") {
		t.Fatalf("hel commits %+v, want one render commit naming the lost region", c)
	}
	if v := f.value("hel"); v != (Value{Region: "hel", PromotedFrom: "fsn"}) {
		t.Fatalf("value %+v, want hel promoted from fsn", v)
	}
	if f.p["hel"].PromotedFrom() != "fsn" {
		t.Fatalf("PromotedFrom = %q, want fsn", f.p["hel"].PromotedFrom())
	}
	if !f.p["hel"].Leads() {
		t.Fatal("the promoted region does not lead")
	}
}

// A planned move while both regions are up: the holder renders the move and
// releases only once the target's Git server shows it; the target then takes
// the lease. At no step do both act as writer.
func TestPromoterPlannedMove(t *testing.T) {
	f := bootFsn(t, false)
	f.git["fsn"].Put(regionRepo, ValuePath(fqdn), []byte("region: hel\n"))
	f.run(time.Minute)
	if !f.p["fsn"].Holder.Holds() || f.lease().Holder != "fsn" {
		t.Fatal("fsn released before hel's Git server shows the move")
	}
	c := f.commits("fsn")
	if len(c) != 2 || !strings.HasPrefix(c[1].Message, "continuum: render the writer value (writer hel)") {
		t.Fatalf("fsn commits %+v, want the render of the move", c)
	}
	if f.rendered("fsn", "fsn") != "hel" {
		t.Fatal("fsn's render does not name hel")
	}
	if f.p["fsn"].Leads() {
		t.Fatal("fsn holds the lease until hel shows the move, but the value names hel: fsn no longer leads")
	}
	f.mirror("fsn", "hel")
	f.run(time.Minute)
	if f.p["fsn"].Holder.Holds() || !f.p["hel"].Holder.Holds() || f.lease().Holder != "hel" {
		t.Fatalf("after the mirror: fsn holds=%v hel holds=%v lease %+v, want hel", f.p["fsn"].Holder.Holds(), f.p["hel"].Holder.Holds(), f.lease())
	}
	if len(f.commits("hel")) != 0 {
		t.Fatalf("hel committed %d times; the mirror already carried the move", len(f.commits("hel")))
	}
	if f.p["hel"].PromotedFrom() != "" || f.p["fsn"].PromotedFrom() != "" {
		t.Fatal("a planned move reports a region-loss promotion")
	}
}

// A value naming no region of the Sovereign is not acted on: the writer keeps
// the lease and renders nothing, so no region loses its replica.
func TestPromoterRefusesAValueNamingNoRegion(t *testing.T) {
	for _, value := range []string{"region: nbg\n", "region: hel\npromotedFrom: nbg\n", "region: [\n"} {
		f := bootFsn(t, false)
		gen := f.lease().Generation
		f.git["fsn"].Put(regionRepo, ValuePath(fqdn), []byte(value))
		f.run(5 * time.Minute)
		if !f.p["fsn"].Holder.Holds() || f.lease().Holder != "fsn" || f.lease().Generation != gen+15 {
			t.Fatalf("%q: fsn holds=%v lease %+v; want fsn renewing from generation %d", value, f.p["fsn"].Holder.Holds(), f.lease(), gen)
		}
		if len(f.commits("fsn")) != 1 || f.rendered("fsn", "fsn") != "fsn" || f.rendered("fsn", "hel") != "fsn" {
			t.Fatalf("%q: fsn made %d commits, renders %s/%s; want none past first boot, both naming fsn", value, len(f.commits("fsn")), f.rendered("fsn", "fsn"), f.rendered("fsn", "hel"))
		}
		if f.p["hel"].Holder.Holds() || len(f.commits("hel")) != 0 {
			t.Fatalf("%q: hel acted as writer", value)
		}
	}
}

// The writer stops acting when the witness cannot be reached past its
// deadline, and takes its slot back when the witness answers again.
func TestPromoterWitnessDown(t *testing.T) {
	f := bootFsn(t, true)
	f.w.down = true
	f.run(40 * time.Second)
	if !f.p["fsn"].Holder.Holds() {
		t.Fatal("fsn stopped before its deadline")
	}
	f.run(20 * time.Second)
	if f.p["fsn"].Holder.Holds() || f.p["hel"].Holder.Holds() {
		t.Fatal("a region acts as writer without the witness")
	}
	f.w.down = false
	f.run(20 * time.Second)
	if !f.p["fsn"].Holder.Holds() || f.lease().Holder != "fsn" {
		t.Fatalf("fsn did not take its slot back: lease %+v", f.lease())
	}
	if len(f.commits("hel")) != 0 {
		t.Fatal("hel committed")
	}
}

// promoteHel runs the region loss of fsn until hel, with auto promotion, holds
// the lease and its value names hel promoted from fsn.
func promoteHel(t *testing.T) *fleet {
	t.Helper()
	f := bootFsn(t, true)
	f.down["fsn"] = true
	f.run(5*time.Minute + 20*time.Second)
	if l := f.lease(); l.Holder != "hel" || f.value("hel") != (Value{Region: "hel", PromotedFrom: "fsn"}) {
		t.Fatalf("lease %+v, value on hel %+v; want hel promoted from fsn", l, f.value("hel"))
	}
	return f
}

// A region that returns while the holder's lease has expired reads the value
// on the holder's Git server, not its own copy from before the loss, and does
// not take the lease while that value names the holder.
func TestPromoterReturningRegionReadsTheLastHolder(t *testing.T) {
	f := promoteHel(t)
	f.paused["hel"] = true
	f.run(80 * time.Second)
	if f.lease().HeldAt(f.clk.Now()) {
		t.Fatalf("lease %+v still live; the sequence needs it expired", f.lease())
	}
	f.down["fsn"] = false
	n := f.putCount()
	f.run(time.Minute)
	if l := f.lease(); l.Holder != "hel" || f.p["fsn"].Holder.Holds() {
		t.Fatalf("lease %+v, fsn holds=%v; the returning region took the lease from its own stale value", l, f.p["fsn"].Holder.Holds())
	}
	if got := f.putsBy("fsn", n); got != 0 || len(f.commits("fsn")) != 1 {
		t.Fatalf("fsn sent %d lease requests and made %d commits, want none past first boot", got, len(f.commits("fsn")))
	}
	f.paused["hel"] = false
	f.run(time.Minute)
	if !f.p["hel"].Holder.Holds() || f.lease().Holder != "hel" || len(f.commits("fsn")) != 1 {
		t.Fatalf("hel holds=%v lease %+v fsn commits %d; want hel the writer again", f.p["hel"].Holder.Holds(), f.lease(), len(f.commits("fsn")))
	}
}

// A region that returns while the last holder's Git server does not answer
// follows that holder as a lost writer: it waits RegionLoss before it promotes
// itself, and never acts on its own copy of the value.
func TestPromoterReturningRegionFollowsASilentHolder(t *testing.T) {
	f := promoteHel(t)
	f.down["hel"] = true
	f.down["fsn"] = false
	n := f.putCount()
	f.run(4 * time.Minute)
	if got := f.putsBy("fsn", n); got != 0 || f.p["fsn"].Holder.Holds() || len(f.commits("fsn")) != 1 {
		t.Fatalf("fsn sent %d lease requests, holds=%v, %d commits before RegionLoss; want none", got, f.p["fsn"].Holder.Holds(), len(f.commits("fsn")))
	}
	f.run(80 * time.Second)
	c := f.commits("fsn")
	if l := f.lease(); l.Holder != "fsn" || len(c) != 2 || !strings.HasPrefix(c[1].Message, "continuum: writer region fsn, promoted from hel") {
		t.Fatalf("lease %+v, fsn commits %+v; want fsn promoted from hel after RegionLoss", l, c)
	}
	if v := f.value("fsn"); v != (Value{Region: "fsn", PromotedFrom: "hel"}) {
		t.Fatalf("value %+v, want fsn promoted from hel", v)
	}
}

// halfDone runs an auto promotion of hel whose one commit fails: hel holds the
// lease and its Git server still holds the value naming fsn.
func halfDone(t *testing.T) *fleet {
	t.Helper()
	f := bootFsn(t, true)
	f.hook["hel"].onCommit = failOnce(gitwrite.ErrUnavailable)
	f.down["fsn"] = true
	f.run(5*time.Minute + 20*time.Second)
	if !f.p["hel"].Holder.Holds() || len(f.commits("hel")) != 0 || f.value("hel") != (Value{Region: "fsn"}) {
		t.Fatalf("hel holds=%v commits %d value %+v; want the lease taken and the commit failed", f.p["hel"].Holder.Holds(), len(f.commits("hel")), f.value("hel"))
	}
	return f
}

// The next step finishes a promotion whose commit failed, without waiting for
// the lost region's render.
func TestPromoterFinishesAHalfDonePromotion(t *testing.T) {
	f := halfDone(t)
	f.run(20 * time.Second)
	c := f.commits("hel")
	if len(c) != 1 || !strings.HasPrefix(c[0].Message, "continuum: writer region hel, promoted from fsn") {
		t.Fatalf("hel commits %+v, want the one promotion commit", c)
	}
	if v := f.value("hel"); v != (Value{Region: "hel", PromotedFrom: "fsn"}) {
		t.Fatalf("value %+v, want hel promoted from fsn", v)
	}
	if !f.p["hel"].Holder.Holds() || f.p["hel"].PromotedFrom() != "fsn" {
		t.Fatalf("hel holds=%v PromotedFrom %q", f.p["hel"].Holder.Holds(), f.p["hel"].PromotedFrom())
	}
}

// Without auto promotion the holder commits nothing and reports the state once.
func TestPromoterReportsAHalfDonePromotionWithoutAuto(t *testing.T) {
	f := halfDone(t)
	f.p["hel"].Auto = false
	f.run(2 * time.Minute)
	if len(f.commits("hel")) != 0 || !f.p["hel"].Holder.Holds() {
		t.Fatalf("hel made %d commits, holds=%v; want none, still holding", len(f.commits("hel")), f.p["hel"].Holder.Holds())
	}
	log := f.logs["hel"].String()
	if n := strings.Count(log, "writer value names a lost region; to keep this region the writer"); n != 1 || !strings.Contains(log, "lost=fsn") {
		t.Fatalf("state reported %d times, want once naming fsn:\n%s", n, log)
	}
}

// No commit is made once the lease deadline passes, even within one step.
func TestPromoterNoCommitPastTheLeaseDeadline(t *testing.T) {
	f := newFleet(t, false, "fsn", "hel")
	reads := 0
	f.hook["fsn"].onRead = func() {
		// The first read is the value; the second, the first render read of
		// the commit, comes after the lease is taken.
		if reads++; reads == 2 {
			f.clk.Add(61 * time.Second)
		}
	}
	f.step()
	if f.lease().Holder != "fsn" || len(f.commits("fsn")) != 0 {
		t.Fatalf("lease %+v, fsn commits %d; want the lease taken and no commit past its deadline", f.lease(), len(f.commits("fsn")))
	}
	f.run(20 * time.Second)
	if len(f.commits("fsn")) != 1 || !f.p["fsn"].Holder.Holds() {
		t.Fatalf("fsn commits %d holds=%v; want the first-boot commit once the lease is held again", len(f.commits("fsn")), f.p["fsn"].Holder.Holds())
	}
}

// A survivor sends no lease request while the writer renews, however long it
// cannot reach the writer.
func TestPromoterNoLeaseRequestWhileTheWriterRenews(t *testing.T) {
	f := bootFsn(t, true)
	n := f.putCount()
	f.cut[[2]string{"fsn", "hel"}] = true
	f.run(10 * time.Minute)
	if got := f.putsBy("hel", n); got != 0 {
		t.Fatalf("hel sent %d lease requests while fsn renewed, want none", got)
	}
}

// The target of a planned move does not ask for the lease while the holder
// still holds it.
func TestPromoterTargetWaitsForTheRelease(t *testing.T) {
	f := bootFsn(t, false)
	n := f.putCount()
	f.git["fsn"].Put(regionRepo, ValuePath(fqdn), []byte("region: hel\n"))
	f.run(time.Minute)
	if got := f.putsBy("hel", n); got != 0 {
		t.Fatalf("hel sent %d lease requests while fsn held the lease, want none", got)
	}
	if !strings.Contains(f.logs["hel"].String(), "another region holds the lease") {
		t.Fatal("the target does not log why it waits")
	}
}

// A commit that loses a compare-and-swap is not a failed step: the next step
// re-reads and commits.
func TestPromoterCommitConflictIsRetried(t *testing.T) {
	f := bootFsn(t, false)
	f.hook["fsn"].onCommit = failOnce(&gitwrite.ConflictError{Path: RenderedPath(fqdn, "fsn")})
	f.git["fsn"].Put(regionRepo, ValuePath(fqdn), []byte("region: hel\n"))
	f.clk.Add(20 * time.Second)
	if err := f.p["fsn"].Step(context.Background()); err != nil {
		t.Fatalf("a lost compare-and-swap failed the step: %v", err)
	}
	if len(f.commits("fsn")) != 1 || !strings.Contains(f.logs["fsn"].String(), "lost a compare-and-swap") {
		t.Fatalf("fsn commits %d; want the conflict logged and nothing committed", len(f.commits("fsn")))
	}
	f.clk.Add(20 * time.Second)
	if err := f.p["fsn"].Step(context.Background()); err != nil || len(f.commits("fsn")) != 2 {
		t.Fatalf("next step: err %v, fsn commits %d; want the render of the move", err, len(f.commits("fsn")))
	}
}

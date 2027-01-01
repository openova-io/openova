package drill

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/writerlease"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
)

const fqdn = "sovereign.example"

var (
	repo  = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}
	scope = gitwrite.ContinuumFleet(fqdn)
	t0    = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
)

// server is a region's Git server; down makes it stop answering.
type server struct {
	*fake.Writer
	down bool
	// failCommit fails that many commits.
	failCommit int
	// loseReply applies that many commits and loses their replies.
	loseReply int
}

func (s *server) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if s.down {
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	if s.failCommit > 0 {
		s.failCommit--
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	res, err := s.Writer.Commit(ctx, c)
	if s.loseReply > 0 {
		s.loseReply--
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	return res, err
}

func (s *server) Read(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, p string) ([]byte, string, error) {
	if s.down {
		return nil, "", gitwrite.ErrUnavailable
	}
	return s.Writer.Read(ctx, sc, r, p)
}

// pair is a Sovereign of the writer fsn and the survivor hel, seen from hel.
type pair struct {
	t      *testing.T
	now    time.Time
	git    map[string]*server
	answer bool // fsn answers the question whether it is reachable
	leads  bool
	d      *Drill
}

func newPair(t *testing.T, declaration string) *pair {
	p := &pair{t: t, now: t0, answer: true, git: map[string]*server{}}
	for _, r := range []string{"fsn", "hel"} {
		g := fake.New()
		t.Cleanup(g.Close)
		g.Put(repo, writerlease.ValuePath(fqdn), []byte("region: fsn\n"))
		if declaration != "" {
			g.Put(repo, DeclarationPath(fqdn), []byte(declaration))
		}
		p.git[r] = &server{Writer: g}
	}
	p.restart()
	return p
}

// restart is a new Continuum process on hel.
func (p *pair) restart() {
	p.d = &Drill{Self: "hel", Default: "fsn", Regions: []string{"fsn", "hel"}, FQDN: fqdn, Repo: repo,
		Git:       func(r string) gitwrite.Writer { return p.git[r] },
		Reachable: func(context.Context, string) bool { return p.answer },
		Leads:     func() bool { return p.leads },
		Now:       func() time.Time { return p.now },
	}
}

// ticks steps every 10 s, n times, and mirrors fsn's record after each step.
func (p *pair) ticks(n int, mirror bool) {
	p.t.Helper()
	for range n {
		_ = p.d.Step(context.Background())
		if mirror {
			p.mirror()
		}
		p.now = p.now.Add(10 * time.Second)
	}
}

func (p *pair) mirror() {
	if data, _, err := p.git["fsn"].Read(context.Background(), scope, repo, RecordPath(fqdn, "d1", "hel")); err == nil {
		p.git["hel"].Put(repo, RecordPath(fqdn, "d1", "hel"), data)
	}
}

func (p *pair) lose() { p.git["fsn"].down, p.answer = true, false }

func (p *pair) record(region string) *Record {
	p.t.Helper()
	data, _, err := p.git[region].Writer.Read(context.Background(), scope, repo, RecordPath(fqdn, "d1", "hel"))
	if err != nil {
		return nil
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		p.t.Fatal(err)
	}
	return &r
}

func (p *pair) ended(region, phase, reason string) *Record {
	p.t.Helper()
	r := p.record(region)
	if r == nil || r.Phase != phase || !strings.Contains(r.Reason, reason) {
		p.t.Fatalf("want a record %s with %q on %s, got %+v", phase, reason, region, r)
	}
	return r
}

func declared(lost, from, until string) string {
	return "name: d1\nlostRegion: " + lost + "\nfrom: " + from + "\nuntil: " + until + "\n"
}

var good = declared("fsn", "2026-12-28T10:00:00Z", "2026-12-28T11:00:00Z")

func TestMeasuresALoss(t *testing.T) {
	p := newPair(t, good)
	p.ticks(6, true) // writes 1, 2, 3 at 0, 20 and 40 s, all mirrored
	if r := p.record("fsn"); r.Phase != Armed || r.Seq != 3 {
		t.Fatalf("want 3 confirmed writes, got %+v", r)
	}
	before := len(p.git["hel"].Commits())
	p.lose()           // at 60 s
	p.ticks(30, false) // until 360 s
	if n := len(p.git["hel"].Commits()); n != before {
		t.Fatalf("the drill wrote %d commits to the mirror before it led", n-before)
	}
	p.leads = true
	p.ticks(2, false)
	r := p.ended("hel", Recovered, "")
	m := r.Services["git"]
	if m.LastAcknowledged.Seq != 3 || m.Found.Seq != 3 || m.LostWrites != 0 {
		t.Errorf("want write 3 confirmed and found, got %+v", m)
	}
	// From write 3 (40 s) to the first accepted write (360 s); the loss is
	// seen at 60 s, so at most 20 s of commits are lost.
	if m.RecoverySeconds != 320 || m.DataLossSeconds == nil || *m.DataLossSeconds != 20 {
		t.Errorf("want 320 s and 20 s, got %+v", m)
	}
}

func TestCountsTheConfirmedWritesTheSurvivorLacks(t *testing.T) {
	p := newPair(t, good)
	p.ticks(2, true)  // write 1 is mirrored
	p.ticks(4, false) // writes 2 and 3 are not
	p.lose()
	p.ticks(6, false)
	p.leads = true
	p.ticks(1, false)
	m := p.ended("hel", Recovered, "").Services["git"]
	if m.LostWrites != 2 || m.Found.Seq != 1 || m.DataLossSeconds == nil || *m.DataLossSeconds != 60 {
		t.Errorf("want 2 writes and 60 s lost, got %+v", m)
	}
}

// Without any mirrored write the loss reaches back to the first write.
func TestSurvivorHoldsNoWrite(t *testing.T) {
	p := newPair(t, good)
	p.ticks(6, false)
	p.lose()
	p.ticks(2, false)
	p.leads = true
	p.ticks(1, false)
	if m := p.ended("hel", Recovered, "").Services["git"]; m.LostWrites != 3 || m.DataLossSeconds != nil {
		t.Errorf("want 3 writes lost and no bound on the time, got %+v", m)
	}
}

// A Git server that fails while its region answers is not a lost region, and
// one confirmed write takes a seen loss back.
func TestABreakIsNoLoss(t *testing.T) {
	p := newPair(t, good)
	p.ticks(2, true)
	p.git["fsn"].down = true
	p.ticks(4, false)
	if !p.d.lostAt.IsZero() {
		t.Error("a Git server that fails while the region answers counts as a lost region")
	}
	p.answer = false
	p.ticks(4, false)
	if p.d.lostAt.IsZero() {
		t.Error("the lost region is not seen")
	}
	p.git["fsn"].down, p.answer = false, true
	p.ticks(2, true)
	if !p.d.lostAt.IsZero() || p.record("fsn").Seq != 2 {
		t.Errorf("a confirmed write does not take the loss back: %+v", p.record("fsn"))
	}
	p.leads = true
	p.ticks(1, false)
	p.ended("hel", Failed, "answered when region hel became the writer")
}

// A Continuum that restarted after the last confirmed write cannot know it,
// and says so instead of a number.
func TestARestartDuringTheLossMeasuresNothing(t *testing.T) {
	p := newPair(t, good)
	p.ticks(4, true)
	p.lose()
	p.restart()
	p.ticks(4, false)
	p.leads = true
	p.ticks(1, false)
	if r := p.ended("hel", Failed, "the Continuum restarted"); r.Services != nil {
		t.Errorf("a failed drill holds numbers: %+v", r.Services)
	}
}

// A restart while armed goes on with the numbers.
func TestARestartWhileArmedGoesOn(t *testing.T) {
	p := newPair(t, good)
	p.ticks(4, true)
	p.restart()
	p.ticks(2, true)
	if r := p.record("fsn"); r.Seq != 3 || !r.ArmedAt.Equal(t0) {
		t.Errorf("want write 3 of the drill armed at %s, got %+v", t0, r)
	}
}

// The first accepted write holds the facts: when the end cannot be written, a
// restarted Continuum ends the drill from them, with a later time.
func TestTheFactsSurviveARestartAfterTheFirstWrite(t *testing.T) {
	p := newPair(t, good)
	p.ticks(2, true)
	p.lose()
	p.ticks(2, false)
	p.leads = true
	first := &firstOnly{server: p.git["hel"]}
	p.d.Git = func(r string) gitwrite.Writer {
		if r == "hel" {
			return first
		}
		return p.git[r]
	}
	p.ticks(1, false) // at 40 s
	p.ended("hel", Recovering, "")
	p.restart()
	p.ticks(1, false) // at 50 s
	m := p.ended("hel", Recovered, "").Services["git"]
	if m.LastAcknowledged.Seq != 1 || m.Found.Seq != 1 || m.RecoverySeconds != 50 {
		t.Errorf("want the facts of the first pass and 50 s, got %+v", m)
	}
}

// firstOnly accepts one commit.
type firstOnly struct {
	*server
	n int
}

func (f *firstOnly) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	f.n++
	if f.n > 1 {
		return gitwrite.Result{}, gitwrite.ErrUnavailable
	}
	return f.server.Commit(ctx, c)
}

// The time runs until the survivor accepts a write, not until it leads.
func TestARefusedFirstWriteCostsTime(t *testing.T) {
	p := newPair(t, good)
	p.ticks(2, true)
	p.lose()
	p.ticks(2, false)
	p.leads = true
	p.git["hel"].failCommit = 3
	p.ticks(4, false) // refused at 40, 50 and 60 s, accepted at 70 s
	if m := p.ended("hel", Recovered, "").Services["git"]; m.RecoverySeconds != 70 {
		t.Errorf("want 70 s, got %d", m.RecoverySeconds)
	}
}

func TestExpiresWithoutALoss(t *testing.T) {
	p := newPair(t, declared("fsn", "2026-12-28T10:00:00Z", "2026-12-28T10:01:00Z"))
	p.ticks(12, true)
	r := p.ended("fsn", Expired, "was not lost")
	if r.Seq != 4 {
		t.Errorf("want 3 numbered writes and the end, got %d", r.Seq)
	}
	p.restart()
	p.now = t0
	p.ticks(3, true)
	if p.record("fsn").Seq != 4 {
		t.Error("an ended drill runs again")
	}
}

// A loss inside the period is measured to its end, also after the period.
func TestARecoveryAfterThePeriodIsMeasured(t *testing.T) {
	p := newPair(t, declared("fsn", "2026-12-28T10:00:00Z", "2026-12-28T10:01:00Z"))
	p.ticks(4, true)
	p.lose()
	p.ticks(100, false)
	p.leads = true
	p.ticks(1, false)
	if m := p.ended("hel", Recovered, "").Services["git"]; m.RecoverySeconds != 1020 {
		t.Errorf("want 1020 s, got %d", m.RecoverySeconds)
	}
}

// Nothing is written without a drill that may run now.
func TestWritesNothing(t *testing.T) {
	for what, decl := range map[string]string{
		"no declaration":             "",
		"before the period":          declared("fsn", "2026-12-28T12:00:00Z", "2026-12-28T12:30:00Z"),
		"after the period":           declared("fsn", "2026-12-28T08:00:00Z", "2026-12-28T08:30:00Z"),
		"longer than the maximum":    declared("fsn", "2026-12-28T10:00:00Z", "2026-12-28T11:00:01Z"),
		"no period":                  "name: d1\nlostRegion: fsn\n",
		"an unknown region":          declared("ash", "2026-12-28T10:00:00Z", "2026-12-28T11:00:00Z"),
		"the measuring region":       declared("hel", "2026-12-28T10:00:00Z", "2026-12-28T11:00:00Z"),
		"a name that leaves the dir": strings.Replace(good, "d1", "../../regions/fsn", 1),
		"not YAML":                   "name: [",
	} {
		p := newPair(t, decl)
		p.ticks(6, false)
		if n := len(p.git["fsn"].Commits()) + len(p.git["hel"].Commits()); n != 0 {
			t.Errorf("%s: the drill wrote %d commits", what, n)
		}
	}
	// The writer itself is declared lost, and leads.
	p := newPair(t, declared("hel", "2026-12-28T10:00:00Z", "2026-12-28T11:00:00Z"))
	p.leads = true
	p.ticks(6, false)
	if n := len(p.git["fsn"].Commits()) + len(p.git["hel"].Commits()); n != 0 {
		t.Errorf("the region that is to be lost wrote %d commits", n)
	}
	p = newPair(t, good)
	p.git["fsn"].Put(repo, writerlease.ValuePath(fqdn), []byte("region: hel\n"))
	p.ticks(6, false)
	if n := len(p.git["fsn"].Commits()); n != 0 {
		t.Errorf("the region that is to be lost is not the writer, and the drill wrote %d commits to it", n)
	}
}

// One failed attempt is no loss when the region answers again and the writer
// then moves by plan.
func TestAPlannedMoveAfterABreakIsNoLoss(t *testing.T) {
	p := newPair(t, good)
	p.ticks(2, true)
	p.lose()
	p.ticks(2, false)
	if p.d.lostAt.IsZero() {
		t.Fatal("the failed attempt marks no loss")
	}
	p.git["fsn"].down, p.answer = false, true
	for _, g := range p.git {
		g.Put(repo, writerlease.ValuePath(fqdn), []byte("region: hel\n"))
	}
	p.ticks(2, false)
	p.leads = true
	p.ticks(1, false)
	if r := p.ended("hel", Failed, "answered when region hel became the writer"); r.Services != nil {
		t.Errorf("a planned move holds the numbers of a loss: %+v", r.Services["git"])
	}
}

// The lease can end between the question at the head of a step and a commit:
// each commit on the survivor's own Git server asks again (0027 R3).
func TestNoCommitOnceTheLeaseEnded(t *testing.T) {
	for what, c := range map[string]struct {
		armed bool
		held  int // how many questions the lease answers with yes
		want  int // commits on hel
	}{
		"the first write":    {true, 1, 0},
		"the measured end":   {true, 2, 1},
		"the end of a fault": {false, 1, 0},
	} {
		p := newPair(t, good)
		if c.armed {
			p.ticks(2, true)
			p.lose()
			p.ticks(2, false)
		}
		asked := 0
		p.d.Leads = func() bool { asked++; return asked <= c.held }
		if err := p.d.Step(context.Background()); err == nil {
			t.Errorf("%s: a write without the lease is not reported", what)
		}
		if n := len(p.git["hel"].Commits()); n != c.want {
			t.Errorf("%s: want %d commits before the lease ended, got %d", what, c.want, n)
		}
		// Once the region leads again, the drill comes to its end.
		p.d.Leads = func() bool { return true }
		p.ticks(1, false)
		if r := p.record("hel"); r == nil || !r.ended() {
			t.Errorf("%s: the drill does not end once the region leads again: %+v", what, r)
		}
	}
}

// A write whose reply is lost can arrive after the loss was seen: then the
// time of the loss is not known, and a negative loss is no measurement.
func TestAWriteThatArrivesAfterTheLossMeasuresNothing(t *testing.T) {
	p := newPair(t, good)
	p.ticks(2, true)
	p.lose()
	p.ticks(2, false) // the loss is seen at 20 s
	p.git["fsn"].down, p.git["fsn"].loseReply = false, 1
	p.ticks(2, true) // write 2, at 40 s, arrives without a reply
	p.git["fsn"].down = true
	p.ticks(2, false)
	p.leads = true
	p.ticks(1, false)
	if r := p.ended("hel", Failed, "took write 2 after"); r.Services != nil {
		t.Errorf("a failed drill holds numbers: %+v", r.Services["git"])
	}
}

// A declaration left standing makes a leading region write nothing after the
// period, unless the drill had begun.
func TestADeclarationLeftStanding(t *testing.T) {
	p := newPair(t, good)
	p.now, p.leads = t0.Add(48*time.Hour), true
	p.ticks(6, false)
	if n := len(p.git["fsn"].Commits()) + len(p.git["hel"].Commits()); n != 0 {
		t.Errorf("a drill that was never armed wrote %d commits days after its period", n)
	}

	// Armed, and nobody saw its end: the record says so.
	p = newPair(t, good)
	p.ticks(2, true)
	p.lose()
	p.restart()
	p.now, p.leads = t0.Add(48*time.Hour), true
	p.ticks(1, false)
	p.ended("hel", Failed, "the Continuum restarted")

	// The first write is in: the drill ends, also after the period.
	p = newPair(t, good)
	p.ticks(2, true)
	p.lose()
	p.ticks(2, false)
	p.leads = true
	asked := 0
	p.d.Leads = func() bool { asked++; return asked <= 2 }
	p.ticks(1, false)
	p.ended("hel", Recovering, "")
	p.restart()
	p.now = t0.Add(2 * time.Hour)
	p.ticks(1, false)
	p.ended("hel", Recovered, "")
}

// What a record says of its drill and its region never decides where the next
// write goes: the declaration and this region do.
func TestTheRecordDoesNotNameItsOwnPath(t *testing.T) {
	p := newPair(t, good)
	p.git["fsn"].Put(repo, RecordPath(fqdn, "d1", "hel"),
		[]byte(`{"drill":"../../../regions/fsn","lostRegion":"hel","measuredBy":"fsn","phase":"armed","seq":4}`))
	p.ticks(1, false)
	commits := p.git["fsn"].Commits()
	if len(commits) != 1 {
		t.Fatalf("want write 5, got %d commits", len(commits))
	}
	if r := p.record("fsn"); r.Seq != 5 || r.Drill != "d1" || r.LostRegion != "fsn" || r.MeasuredBy != "hel" {
		t.Errorf("want write 5 of d1 for the loss of fsn by hel at its own path, got %+v", r)
	}
}

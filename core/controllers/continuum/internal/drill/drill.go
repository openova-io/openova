// Package drill measures a declared loss of the writer region: how long the
// survivor needed to accept commits again and how much confirmed data it lost
// (decision record 0027 R1).
//
// The installation's owner declares a drill as desired state, the file
// DeclarationPath of the region repository. The Continuum never causes the
// loss: the owner takes the region down inside the declared period, and the
// promotion stays the one commit of R4. Each surviving region's Continuum
// commits a numbered line to the writer's Git server until that server and the
// region stop answering, and once it leads, reads from its own Git server
// which line arrived there. Every time comes from the survivor's clock, and
// every bound is rounded against the installation. Two losses are not in the
// number: a region that returns for less than one interval, and the commits
// that a writer region which is only cut off goes on accepting until its lease
// ends, up to a minute after the loss was seen.
//
// The record is a file of the same repository, RecordPath. Until the survivor
// leads, nothing is written to its Git server, which is still a mirror.
package drill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/continuum/internal/writerlease"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// MaxPeriod is the longest declared period.
	MaxPeriod = time.Hour
	// DefaultInterval is the time between two numbered writes. It is also the
	// most by which a measured number exceeds the true one, beside the
	// timeouts of the calls.
	DefaultInterval = 20 * time.Second
	stepTimeout     = 20 * time.Second
)

// Phases of a record. Recovered, Failed and Expired end the drill.
const (
	Armed      = "armed"      // numbered writes reach the writer region
	Recovering = "recovering" // the survivor accepted its first write
	Recovered  = "recovered"  // the loss is measured
	Failed     = "failed"     // the writer moved, and no loss was measured
	Expired    = "expired"    // the period ended without a loss
)

var name = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Declaration is the desired state: this Sovereign is to lose LostRegion
// between From and Until.
type Declaration struct {
	Name       string    `json:"name"`
	LostRegion string    `json:"lostRegion"`
	From       time.Time `json:"from"`
	Until      time.Time `json:"until"`
}

// Mark is one numbered write. WrittenAt is taken before the write is sent.
type Mark struct {
	Seq       int64     `json:"seq"`
	WrittenAt time.Time `json:"writtenAt"`
}

// Measurement holds the raw facts of one service and the numbers they give.
type Measurement struct {
	Method           string    `json:"method"`
	LastAcknowledged Mark      `json:"lastAcknowledged"` // the last write the lost region confirmed
	LostAt           time.Time `json:"lostAt"`           // neither the service nor the region answered
	Found            Mark      `json:"found"`            // the last write the survivor holds; seq 0: none
	FirstAcceptedAt  time.Time `json:"firstAcceptedAt"`  // the survivor confirmed a write
	RecoverySeconds  int64     `json:"recoverySeconds"`  // at most: from lastAcknowledged to firstAcceptedAt
	LostWrites       int64     `json:"lostWrites"`       // confirmed writes the survivor lacks
	// DataLossSeconds is at most, for the commits until lostAt: from found to
	// lostAt. What a region that is only cut off accepts later is not in it.
	// It is absent when the
	// survivor holds no write of the drill: its copy may have stopped long
	// before the drill began, so nothing bounds the loss.
	DataLossSeconds *int64 `json:"dataLossSeconds,omitempty"`
}

// Record is what one surviving region measured. While the drill is armed the
// record itself is the numbered write.
type Record struct {
	Drill      string                  `json:"drill"`
	LostRegion string                  `json:"lostRegion"`
	MeasuredBy string                  `json:"measuredBy"`
	Phase      string                  `json:"phase"`
	Reason     string                  `json:"reason,omitempty"`
	ArmedAt    time.Time               `json:"armedAt"`
	Mark                               // the number and time of this write
	Services   map[string]*Measurement `json:"services,omitempty"`
}

func (r Record) ended() bool {
	return r.Phase == Recovered || r.Phase == Failed || r.Phase == Expired
}

// DeclarationPath is the drill the owner of the Sovereign fqdn declares.
func DeclarationPath(fqdn string) string { return "clusters/" + fqdn + "/continuum/drill.yaml" }

// RecordPath is what region measured in a drill.
func RecordPath(fqdn, drill, region string) string {
	return "clusters/" + fqdn + "/continuum/drills/" + drill + "/" + region + ".json"
}

// Drill is the measuring side of one region.
type Drill struct {
	Self    string
	Default string // the writer region before the writer value exists
	Regions []string
	FQDN    string
	Repo    gitwrite.Repo
	Git     func(region string) gitwrite.Writer
	// Reachable reports whether a region answers now.
	Reachable func(ctx context.Context, region string) bool
	// Leads reports whether this region is the confirmed writer.
	Leads    func() bool
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger

	// What this process saw of the drill cur.
	cur     string
	armedAt time.Time
	last    Mark
	lostAt  time.Time
	tried   time.Time
	ended   bool
	said    string
}

func (d *Drill) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Drill) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// refuse says once why a declared drill is not measured.
func (d *Drill) refuse(why string) {
	if d.said != why {
		d.said = why
		d.log().Warn("loss drill refused", "drill", d.cur, "why", why)
	}
}

// check returns why the declaration cannot be measured ("" = it can).
func (d *Drill) check(decl Declaration) string {
	switch period := decl.Until.Sub(decl.From); {
	case !name.MatchString(decl.Name):
		return fmt.Sprintf("name %q is not a lower-case name", decl.Name)
	case !slices.Contains(d.Regions, decl.LostRegion):
		return fmt.Sprintf("lostRegion %q is not a region of the Sovereign %v", decl.LostRegion, d.Regions)
	case decl.From.IsZero() || period <= 0:
		return "from and until do not name a period"
	case period > MaxPeriod:
		return fmt.Sprintf("the period of %s is longer than %s", period, MaxPeriod)
	}
	return ""
}

// Step does what is due now: nothing without a declared drill.
func (d *Drill) Step(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, stepTimeout)
	defer cancel()
	own := d.Git(d.Self)
	data, _, err := own.Read(ctx, d.scope(), d.Repo, DeclarationPath(d.FQDN))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("loss drill: read the declaration: %w", err)
	}
	var decl Declaration
	if err := yaml.Unmarshal(data, &decl); err != nil {
		d.refuse("the declaration does not parse: " + err.Error())
		return nil
	}
	if decl.Name != d.cur {
		d.cur, d.armedAt, d.last, d.lostAt, d.tried, d.ended, d.said = decl.Name, time.Time{}, Mark{}, time.Time{}, time.Time{}, false, ""
	}
	if why := d.check(decl); why != "" {
		d.refuse(why)
		return nil
	}
	now := d.now()
	if d.ended || decl.LostRegion == d.Self || now.Before(decl.From) {
		return nil
	}
	over := !now.Before(decl.Until)
	if d.Leads() {
		return d.measure(ctx, own, decl, over)
	}
	if over && d.last.Seq == 0 {
		return nil // this process never armed it
	}
	interval := d.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	if !d.tried.IsZero() && now.Sub(d.tried) < interval {
		return nil
	}
	d.tried = now
	return d.probe(ctx, own, decl, over)
}

// probe sends the next numbered write to the writer region. The region counts
// as lost only when the write fails and the region does not answer either; a
// later confirmed write takes that back. Both this region's Git server and the
// target must name the target as the writer: a write never goes to a mirror,
// nor to a lost region that comes back with its old writer value.
func (d *Drill) probe(ctx context.Context, own gitwrite.Writer, decl Declaration, over bool) error {
	git := d.Git(decl.LostRegion)
	err := func() error {
		for _, on := range []gitwrite.Writer{own, git} {
			writer, err := d.writerOn(ctx, on)
			if err != nil {
				return err
			}
			if writer != decl.LostRegion {
				d.refuse(fmt.Sprintf("lostRegion %s is not the writer region %s", decl.LostRegion, writer))
				return nil
			}
		}
		rec, sha, err := d.read(ctx, git, decl)
		if err != nil {
			return err
		}
		if rec.ended() {
			d.ended = true
			return nil
		}
		rec.Phase = Armed
		if over {
			rec.Phase, rec.Reason = Expired, "the period ended and region "+decl.LostRegion+" was not lost, or answered again before another region led"
		}
		mark, err := d.write(ctx, git, &rec, sha)
		if err != nil {
			return err
		}
		if d.last.Seq == 0 {
			d.log().Info("loss drill armed", "drill", decl.Name, "lostRegion", decl.LostRegion, "until", decl.Until)
		}
		d.armedAt, d.last, d.lostAt, d.ended = rec.ArmedAt, mark, time.Time{}, over
		return nil
	}()
	if err == nil {
		return nil
	}
	// Reads and writes share one deadline; the question whether the region
	// answers must not inherit a spent one.
	askCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if d.last.Seq > 0 && d.lostAt.IsZero() && !d.Reachable(askCtx, decl.LostRegion) {
		d.lostAt = d.now()
		d.log().Warn("loss drill: the writer region is lost", "drill", decl.Name, "lostRegion", decl.LostRegion, "lastAcknowledged", d.last.Seq)
	}
	return fmt.Errorf("loss drill: numbered write on %s: %w", decl.LostRegion, err)
}

// measure runs on the survivor once it leads: it reads which numbered write
// arrived, writes the next one, and records the numbers. A region that answers
// again by then takes a seen loss back: the move may be a planned one.
func (d *Drill) measure(ctx context.Context, own gitwrite.Writer, decl Declaration, over bool) error {
	rec, sha, err := d.read(ctx, own, decl)
	if err != nil {
		return fmt.Errorf("loss drill: read the survivor's record: %w", err)
	}
	if rec.ended() {
		d.ended = true
		return nil
	}
	if rec.Phase != Recovering {
		if over && d.last.Seq == 0 && rec.Seq == 0 {
			return nil // the drill was never armed
		}
		if d.last.Seq > 0 {
			if d.Reachable(ctx, decl.LostRegion) {
				d.lostAt = time.Time{}
			} else if d.lostAt.IsZero() {
				d.lostAt = d.now()
			}
		}
		switch {
		case d.last.Seq == 0:
			return d.fail(ctx, own, rec, sha, "no write on region "+decl.LostRegion+" was confirmed to this Continuum before region "+d.Self+
				" became the writer: it was not the writer, was lost before the drill was armed, or the Continuum restarted since")
		case d.lostAt.IsZero():
			return d.fail(ctx, own, rec, sha, "region "+decl.LostRegion+" answered when region "+d.Self+" became the writer: no loss is measured")
		case rec.WrittenAt.After(d.lostAt):
			return d.fail(ctx, own, rec, sha, fmt.Sprintf("region %s took write %d after its loss was seen: the time of the loss is not known", decl.LostRegion, rec.Seq))
		}
		found := rec.Mark
		// The facts go in with the first write, so a restart keeps them.
		rec.Phase, rec.ArmedAt = Recovering, d.armedAt
		rec.Services = map[string]*Measurement{"git": {
			Method:           "numbered commits on the default branch of the region repository",
			LastAcknowledged: d.last, LostAt: d.lostAt, Found: found,
		}}
		rec.Seq = max(rec.Seq, d.last.Seq)
		if _, err := d.writeOwn(ctx, own, &rec, sha); err != nil {
			return fmt.Errorf("loss drill: first write on the survivor: %w", err)
		}
		accepted := d.now()
		if rec, sha, err = d.read(ctx, own, decl); err != nil {
			return fmt.Errorf("loss drill: read the first write back: %w", err)
		}
		return d.finish(ctx, own, rec, sha, accepted)
	}
	// An earlier pass got the first write in and not the end: it was accepted
	// before now.
	return d.finish(ctx, own, rec, sha, d.now())
}

func (d *Drill) finish(ctx context.Context, own gitwrite.Writer, rec Record, sha string, accepted time.Time) error {
	m := rec.Services["git"]
	if m == nil {
		return d.fail(ctx, own, rec, sha, "the record lost its measured facts")
	}
	m.FirstAcceptedAt = accepted
	m.RecoverySeconds = seconds(accepted.Sub(m.LastAcknowledged.WrittenAt))
	m.LostWrites = max(0, m.LastAcknowledged.Seq-m.Found.Seq)
	loss := "not bounded: the survivor holds no write of the drill"
	if m.Found.Seq > 0 {
		s := seconds(m.LostAt.Sub(m.Found.WrittenAt))
		m.DataLossSeconds, loss = &s, fmt.Sprintf("at most %d s", s)
	}
	rec.Phase = Recovered
	if _, err := d.writeOwn(ctx, own, &rec, sha); err != nil {
		return fmt.Errorf("loss drill: write the record: %w", err)
	}
	d.ended = true
	d.log().Info("loss drill measured", "drill", rec.Drill, "lostRegion", rec.LostRegion,
		"recoverySeconds", m.RecoverySeconds, "lostWrites", m.LostWrites, "dataLoss", loss)
	return nil
}

func (d *Drill) fail(ctx context.Context, own gitwrite.Writer, rec Record, sha, why string) error {
	rec.Phase, rec.Reason, rec.Services = Failed, why, nil
	if _, err := d.writeOwn(ctx, own, &rec, sha); err != nil {
		return fmt.Errorf("loss drill: write the record: %w", err)
	}
	d.ended = true
	d.log().Warn("loss drill failed", "drill", rec.Drill, "why", why)
	return nil
}

// seconds rounds up: a number is never smaller than what was measured.
func seconds(t time.Duration) int64 { return int64(math.Ceil(t.Seconds())) }

func (d *Drill) scope() gitwrite.Scope { return gitwrite.ContinuumFleet(d.FQDN) }

// writerOn is the writer region a Git server names.
func (d *Drill) writerOn(ctx context.Context, git gitwrite.Writer) (string, error) {
	data, _, err := git.Read(ctx, d.scope(), d.Repo, writerlease.ValuePath(d.FQDN))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return d.Default, nil
	}
	if err != nil {
		return "", err
	}
	v, err := writerlease.ParseValue(data)
	return v.Region, err
}

// read is this region's record of the drill on a Git server; a missing one is
// a record without a number. The drill, its lost region and the measuring
// region come from the declaration and this region, never from the file: write
// takes its path from them.
func (d *Drill) read(ctx context.Context, git gitwrite.Writer, decl Declaration) (Record, string, error) {
	named := Record{Drill: decl.Name, LostRegion: decl.LostRegion, MeasuredBy: d.Self}
	data, sha, err := git.Read(ctx, d.scope(), d.Repo, RecordPath(d.FQDN, decl.Name, d.Self))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return named, gitwrite.AbsentSHA, nil
	}
	if err != nil {
		return named, "", err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return named, "", fmt.Errorf("the record does not parse: %w", err)
	}
	rec.Drill, rec.LostRegion, rec.MeasuredBy = named.Drill, named.LostRegion, named.MeasuredBy
	return rec, sha, nil
}

// writeOwn is write on this region's own Git server: only while this region
// leads, asked right before each commit (decision record 0027 R3).
func (d *Drill) writeOwn(ctx context.Context, own gitwrite.Writer, rec *Record, sha string) (Mark, error) {
	if !d.Leads() {
		return Mark{}, fmt.Errorf("region %s no longer leads", d.Self)
	}
	return d.write(ctx, own, rec, sha)
}

// write commits rec as the next numbered write, on condition that the file is
// still the one read.
func (d *Drill) write(ctx context.Context, git gitwrite.Writer, rec *Record, sha string) (Mark, error) {
	rec.Mark = Mark{Seq: rec.Seq + 1, WrittenAt: d.now()}
	if rec.ArmedAt.IsZero() {
		rec.ArmedAt = rec.WrittenAt
	}
	body, err := json.Marshal(rec) // one line: the gate reads it by line
	if err != nil {
		return Mark{}, err
	}
	_, err = git.Commit(ctx, gitwrite.Change{
		Scope: d.scope(), Repo: d.Repo,
		Files: []gitwrite.FileChange{{Path: RecordPath(d.FQDN, rec.Drill, d.Self), Op: gitwrite.OpUpsert,
			Content: append(body, '\n'), IfMatch: sha}},
		Summary:  gitwrite.Summary(fmt.Sprintf("continuum: loss drill %s, write %d", rec.Phase, rec.Seq)),
		ChangeID: gitwrite.NewChangeID(),
		Via:      gitwrite.ViaController,
	})
	return rec.Mark, err
}

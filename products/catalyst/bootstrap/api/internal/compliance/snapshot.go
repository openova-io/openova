package compliance

// The daily posture snapshot, route R16 (the history) and route R20 (a
// snapshot now) (CMP-131). A snapshot is one file committed once to the
// record folder of the compliance area in the fleet repository,
// SnapshotPath: the posture of the Sovereign, of each delivered region and
// of each Organization, Environment and Application, the frameworks, the
// decision counts and the producers, as the read model answers them at the
// instant of the capture. A snapshot is never rewritten and a missed day is
// never filled in afterwards: a day without a file is a gap of the history.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const (
	// SnapshotSchema names the format of a snapshot file.
	SnapshotSchema = "openova.io/posture-snapshot/v1"
	// SnapshotAt is when, after midnight UTC, the snapshot of the day is taken.
	SnapshotAt = 10 * time.Minute
	// SnapshotRetry is the wait after a capture that failed; past midnight the day stays a gap.
	SnapshotRetry = 15 * time.Minute
	// ScopeRegion is the scope of the posture of one region in a snapshot: its id is the cluster.
	ScopeRegion = "region"
	// maxHistoryDays is the longest window of route R16.
	maxHistoryDays = 366
)

// SnapshotDir is the folder of the snapshots of the Sovereign fqdn: one
// folder per year below it.
func SnapshotDir(fqdn string) string { return "clusters/" + fqdn + "/evidence/posture" }

// SnapshotPath is the file of the snapshot of the day of at (UTC).
func SnapshotPath(fqdn string, at time.Time) string {
	d := at.UTC().Format(time.DateOnly)
	return SnapshotDir(fqdn) + "/" + d[:4] + "/" + d + ".json"
}

// DecisionCounts are the decisions of the cluster of the snapshot: active and
// pending waivers, open and overdue remediation requests.
type DecisionCounts struct {
	Active             int `json:"active"`
	Pending            int `json:"pending"`
	RemediationOpen    int `json:"remediationOpen"`
	RemediationOverdue int `json:"remediationOverdue"`
}

type snapshotAxis struct {
	ID          string `json:"id"`
	Value       *int   `json:"value"`
	Num         int    `json:"num"`
	Den         int    `json:"den"`
	Subjects    int    `json:"subjects"`
	NotMeasured int    `json:"notMeasured"`
	Reason      string `json:"reason,omitempty"` // with value null: why, as route R1 says it
}

// snapshotScope is the posture of one scope, as route R1 answers it.
type snapshotScope struct {
	Scope   string         `json:"scope"`
	ID      string         `json:"id"`
	Cluster string         `json:"cluster"`
	Overall *int           `json:"overall"`
	Level   string         `json:"level"`
	Partial bool           `json:"partial"`
	Axes    []snapshotAxis `json:"axes"`
	Counts  countsRow      `json:"counts"`
}

type snapshotFramework struct {
	ID       string           `json:"id"`
	Score    *int             `json:"score"`
	Coverage *int             `json:"coverage"`
	Controls *frameworkCounts `json:"controls"`         // null: the report of the framework is not read
	Reason   string           `json:"reason,omitempty"` // why the controls are null, as route R14 says it
}

// snapshotProducer is a producer of a region as route R18 answers it.
type snapshotProducer struct {
	Cluster string `json:"cluster"`
	ProducerRow
}

// snapshotDoc is the content of a snapshot file. It is read for a year and
// never corrected, so a part that was not read is null with its reason
// beside it, never an empty list or zeros.
type snapshotDoc struct {
	Schema           string              `json:"schema"`
	Sovereign        string              `json:"sovereign"`
	Date             string              `json:"date"`
	CapturedAt       time.Time           `json:"capturedAt"`
	ModelVersion     string              `json:"modelVersion"`
	Regions          []RegionAnswer      `json:"regions"`
	Scopes           []snapshotScope     `json:"scopes"`
	Frameworks       []snapshotFramework `json:"frameworks"` // null: not read, frameworksReason says why
	FrameworksReason string              `json:"frameworksReason,omitempty"`
	Decisions        *DecisionCounts     `json:"decisions"` // null: not read, decisionsReason says why
	DecisionsReason  string              `json:"decisionsReason,omitempty"`
	Producers        []snapshotProducer  `json:"producers"`
}

// snapshotOrder sorts the scopes of a snapshot: the Sovereign, the regions, then
// the Organizations, Environments and Applications, each by id.
var snapshotOrder = map[string]int{ScopeSovereign: 0, ScopeRegion: 1, ScopeOrganization: 2, ScopeEnvironment: 3, ScopeApplication: 4}

func snapshotScopeOf(p postureRow) snapshotScope {
	out := snapshotScope{Scope: p.Scope, ID: p.ID, Cluster: p.Cluster, Overall: p.Overall, Level: p.Level, Partial: p.Partial, Axes: []snapshotAxis{}, Counts: p.Counts}
	for _, a := range p.Axes {
		out.Axes = append(out.Axes, snapshotAxis{ID: a.ID, Value: a.Value, Num: a.Num, Den: a.Den, Subjects: a.Subjects, NotMeasured: a.NotMeasured, Reason: a.Reason})
	}
	return out
}

// within is the scope (scope, id) in the read of iv, a view of the
// Sovereign: the region id alone for the scope region, as inView with that
// filter answers it, else the subjects of the scope in each region of iv, as
// inView with that scope answers it. A snapshot reads the read model once, so
// that each of its rows holds the same findings.
func (iv inView) within(scope, id string) inView {
	out := iv
	out.parts = nil
	if scope == ScopeRegion {
		out.cluster, out.regions = id, nil
		for _, a := range iv.regions {
			if a.Cluster == id {
				out.regions = append(out.regions, a)
			}
		}
	}
	for _, sc := range iv.parts {
		if scope == ScopeRegion && sc.cluster != id {
			continue
		}
		if scope != ScopeRegion {
			kept := scoped{cluster: sc.cluster, model: sc.model, view: sc.view}
			for i, s := range sc.subjects {
				if inScope(s, scope, id) {
					kept.subjects, kept.judged = append(kept.subjects, s), append(kept.judged, sc.judged[i])
				}
			}
			sc = kept
		}
		out.parts = append(out.parts, sc)
	}
	return out
}

// frameworksOf is the frameworks of a snapshot, as route R14 lists them at
// the scope of the Sovereign without drafts. They are judged on the findings
// of t's region: when that region is not delivered they are not read, nil
// with the reason. A framework whose report is not read has controls nil
// with the reason of R14.
func frameworksOf(t Target, iv inView) ([]snapshotFramework, string) {
	i := slices.IndexFunc(iv.parts, func(sc scoped) bool { return sc.cluster == t.Cluster })
	if i < 0 {
		why := "it is not read"
		for _, a := range iv.regions {
			if a.Cluster == t.Cluster && a.Reason != "" {
				why = a.Reason
			}
		}
		return nil, "The frameworks are judged on the findings of the region " + t.Cluster + ", which are not delivered: " + why
	}
	sc := iv.parts[i]
	in, out := sc.frameworkInput(t, true), []snapshotFramework{}
	for _, f := range sc.model.Frameworks {
		if !shown(f, false, true) {
			continue
		}
		row, _ := in.judge(f)
		sf := snapshotFramework{ID: row.ID, Score: row.Score, Coverage: row.Coverage, Controls: &row.Controls, Reason: row.Reason}
		if row.Reason != "" {
			sf.Controls = nil
		}
		out = append(out, sf)
	}
	return out, ""
}

// snapshotOf is the snapshot of the Sovereign of fqdn read through t at now,
// from one read of the read model. It is refused with the error of route R1
// when no region is delivered. decisions counts the decisions of t's region
// (nil: the API reads none).
func snapshotOf(t Target, fqdn string, now time.Time, decisions func(Target, time.Time) (DecisionCounts, error)) (snapshotDoc, error) {
	regions := t.regions()
	iv, err := t.Model.inView(regions, "", ScopeSovereign, "")
	if err != nil {
		return snapshotDoc{}, err
	}
	now = now.UTC().Truncate(time.Second)
	whole := iv.postureRow(ScopeSovereign, "")
	doc := snapshotDoc{Schema: SnapshotSchema, Sovereign: fqdn, Date: now.Format(time.DateOnly), CapturedAt: now, ModelVersion: whole.ModelVersion,
		Regions: iv.regions, Scopes: []snapshotScope{snapshotScopeOf(whole)}, Producers: []snapshotProducer{}}
	refs := map[ScopeRef]bool{}
	for _, sc := range iv.parts {
		row := snapshotScopeOf(iv.within(ScopeRegion, sc.cluster).postureRow(ScopeSovereign, ""))
		row.Scope, row.ID = ScopeRegion, sc.cluster
		doc.Scopes = append(doc.Scopes, row)
		for _, s := range sc.subjects {
			for _, ref := range ScopesOf(s) {
				if ref.Scope == ScopeOrganization || ref.Scope == ScopeEnvironment || ref.Scope == ScopeApplication {
					refs[ref] = true
				}
			}
		}
	}
	for ref := range refs {
		doc.Scopes = append(doc.Scopes, snapshotScopeOf(iv.within(ref.Scope, ref.ID).postureRow(ref.Scope, ref.ID)))
	}
	sort.Slice(doc.Scopes, func(i, j int) bool {
		a, b := doc.Scopes[i], doc.Scopes[j]
		return snapshotOrder[a.Scope] < snapshotOrder[b.Scope] || snapshotOrder[a.Scope] == snapshotOrder[b.Scope] && a.ID < b.ID
	})
	doc.Frameworks, doc.FrameworksReason = frameworksOf(t, iv)
	if decisions == nil {
		doc.DecisionsReason = "The API reads no decision"
	} else if n, err := decisions(t, now); err != nil {
		doc.DecisionsReason = "The decisions are not read: " + err.Error()
	} else {
		doc.Decisions = &n
	}
	rows, _ := t.Model.clusterRows(regions, now) // the second value is when the stream wakes, not an error
	for _, r := range rows {
		for _, p := range r.Producers {
			doc.Producers = append(doc.Producers, snapshotProducer{Cluster: r.Cluster, ProducerRow: p})
		}
	}
	return doc, nil
}

// heldSnapshot is one snapshot file as the history last read it.
type heldSnapshot struct {
	blob   string
	doc    snapshotDoc
	commit string    // "" until CommitOf named it
	failed time.Time // when CommitOf last failed for it
}

// commitRetry is the wait before the commit of a snapshot whose lookup failed is asked again.
const commitRetry = 5 * time.Minute

// Snapshots takes the daily snapshot and reads the history. Git, FQDN and
// Sovereign are required to take one; Git and FQDN to read the history.
type Snapshots struct {
	Git  gitwrite.Writer
	FQDN string // the Sovereign's FQDN: the folder of SnapshotDir
	// Sovereign is the target of the daily snapshot: the cluster every compliance route of the Sovereign reads.
	Sovereign func() (Target, bool)
	// Decisions counts the decisions of the target's cluster at an instant, or
	// says why they are not read; nil: the API reads none. Either way a
	// snapshot then holds decisions null with the reason.
	Decisions func(Target, time.Time) (DecisionCounts, error)
	// CommitOf names the commit that last changed the file at path; nil: the history names no commit.
	CommitOf func(ctx context.Context, path string) (string, error)
	Now      func() time.Time // nil: time.Now
	Log      *slog.Logger     // nil: slog.Default()

	mu    sync.Mutex
	cache map[string]heldSnapshot // by path, for the life of the process
}

func (s *Snapshots) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Snapshots) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// captureTime is the instant of the snapshot of the day of now.
func captureTime(now time.Time) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Add(SnapshotAt)
}

// capture commits the snapshot of t at now, by author (zero: the robot), if
// the file of the day is absent: a file that exists answers a
// *gitwrite.ConflictError (also when its content is the same) and is left
// as it is.
func (s *Snapshots) capture(ctx context.Context, t Target, now time.Time, author gitwrite.Identity, via gitwrite.Via) (snapshotDoc, string, gitwrite.Result, error) {
	doc, err := snapshotOf(t, s.FQDN, now, s.Decisions)
	if err != nil {
		return doc, "", gitwrite.Result{}, err
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return doc, "", gitwrite.Result{}, err
	}
	path, changeID := SnapshotPath(s.FQDN, now), gitwrite.NewChangeID()
	res, err := s.Git.Commit(ctx, gitwrite.Change{Scope: gitwrite.FleetEvidence(s.FQDN), Repo: FleetRepo,
		Files:   []gitwrite.FileChange{{Path: path, Op: gitwrite.OpUpsert, Content: append(b, '\n'), IfMatch: gitwrite.AbsentSHA}},
		Summary: "Posture snapshot " + doc.Date, Author: author, ChangeID: changeID, Via: via,
		Trailers: map[string]string{"Snapshot-Date": doc.Date}})
	if err == nil && !res.Committed { // the library finds the same content before it checks IfMatch: the file exists
		err = &gitwrite.ConflictError{Path: path, Want: gitwrite.AbsentSHA, Current: blobOf(res)}
	}
	if err == nil && len(res.Files) == 1 {
		// The commit is left to CommitOf: the history names the commit Gitea
		// reads for the file, never the one this capture believes it made.
		s.mu.Lock()
		if s.cache == nil {
			s.cache = map[string]heldSnapshot{}
		}
		s.cache[path] = heldSnapshot{blob: res.Files[0].BlobSHA, doc: doc}
		s.mu.Unlock()
	}
	return doc, changeID, res, err
}

func blobOf(res gitwrite.Result) string {
	if len(res.Files) == 0 {
		return ""
	}
	return res.Files[0].BlobSHA
}

// Start takes the snapshot of each day at SnapshotAt past midnight UTC, and
// at start when that instant has passed and the file of the day is absent,
// until ctx ends: no snapshot is taken once it has. Without Git, an FQDN or
// Sovereign, or with ctx ended, it does nothing.
func (s *Snapshots) Start(ctx context.Context) {
	if s == nil || s.Git == nil || s.FQDN == "" || s.Sovereign == nil || ctx.Err() != nil {
		return
	}
	s.log().Info("compliance: the daily posture snapshot timer runs", "sovereign", s.FQDN, "at", SnapshotAt.String()+" past midnight UTC")
	go func() {
		for ctx.Err() == nil {
			timer := time.NewTimer(s.tick(ctx))
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
}

// tick takes the snapshot of the day when its instant has passed, and
// returns the wait until the next try: the next day's instant once the file
// of the day exists (taken now, or before), else SnapshotRetry, never past
// the next day's instant.
func (s *Snapshots) tick(ctx context.Context) time.Duration {
	now := s.now()
	at := captureTime(now)
	if now.Before(at) {
		return at.Sub(now)
	}
	next := at.AddDate(0, 0, 1).Sub(now)
	t, ok := s.sovereign()
	err := errors.New("the compliance aggregator is not wired")
	if ok {
		_, _, _, err = s.capture(ctx, t, now, gitwrite.Identity{}, gitwrite.ViaController)
	}
	if err == nil || gitwrite.IsConflict(err) {
		return next
	}
	s.log().Warn("compliance: the posture snapshot of the day was not taken; trying again", "date", now.Format(time.DateOnly), "err", err)
	return min(SnapshotRetry, next)
}

// sovereign is the target of every snapshot, of the timer and of route R20:
// the cluster every compliance route of the Sovereign reads (Sovereign).
func (s *Snapshots) sovereign() (Target, bool) {
	if s.Sovereign == nil {
		return Target{}, false
	}
	t, ok := s.Sovereign()
	return t, ok && t.Model != nil
}

// gitDown tells whether err is the fleet repository out of reach: the git
// server unavailable, or the repository (or a file just listed) not found.
func gitDown(err error) bool {
	return errors.Is(err, gitwrite.ErrUnavailable) || errors.Is(err, gitwrite.ErrNotFound)
}

// R20 POST /snapshot: a sovereign-admin takes the snapshot of the day now,
// when its file is absent; one that exists is never rewritten (409). The
// file is the Sovereign's, whichever region's id the request names: it holds
// the posture read through Snapshots.Sovereign, as the timer's does.
func (d Deps) snapshot(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	switch {
	case claims == nil || strings.TrimSpace(claims.Email) == "":
		refuse(w, http.StatusUnauthorized, "unauthorized", "The session has ended; sign in again. No snapshot was taken.")
		return
	case !sovereignAdmin(r):
		refuse(w, http.StatusForbidden, "forbidden", "Only a sovereign-admin takes a posture snapshot.")
		return
	}
	if _, ok := d.target(w, r); !ok {
		return
	}
	s := d.Snapshots
	if s == nil || s.Git == nil || s.FQDN == "" {
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", "the commit library is not configured")
		return
	}
	t, ok := s.sovereign()
	if !ok {
		fail(w, http.StatusServiceUnavailable, "not-wired", "", "the compliance aggregator of the Sovereign is not wired")
		return
	}
	now := s.now()
	path := SnapshotPath(s.FQDN, now)
	doc, changeID, res, err := s.capture(r.Context(), t, now, gitwrite.Identity{Name: claims.Email, Email: claims.Email}, gitwrite.ViaAPI)
	switch {
	case gitwrite.IsConflict(err):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "exists", "path": path,
			"detail": "The posture snapshot of " + now.Format(time.DateOnly) + " is committed; a snapshot is never rewritten."})
		return
	case gitDown(err):
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", err.Error())
		return
	case doc.Schema == "" && err != nil: // the read model answered no snapshot
		answer(w, err)
		return
	case err != nil:
		refuse(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.log().Info("compliance: posture snapshot committed", "date", doc.Date, "by", claims.Email, "commit", res.Commit)
	w.Header().Set("Catalyst-Change-Id", changeID)
	// noop, of every write's answer, is false: capture answers a commit that changes nothing as the 409 above.
	writeJSON(w, http.StatusAccepted, map[string]any{"changeId": changeID, "commit": res.Commit, "noop": false, "state": "committed",
		"repo": FleetRepo.Owner + "/" + FleetRepo.Name, "targets": []map[string]string{{"path": path, "op": string(gitwrite.OpUpsert)}}, "date": doc.Date})
}

// historyPoint is the scope in the snapshot of one day.
type historyPoint struct {
	Date    string          `json:"date"`
	Held    bool            `json:"held"` // false: the snapshot holds no posture of the scope
	Overall *int            `json:"overall"`
	Value   *int            `json:"value"` // the value of ?axis=; null without one
	Axes    map[string]*int `json:"axes"`
	Commit  *string         `json:"commit"` // null: not known
}

// compareRow is a scope whose overall differs between the snapshots from and
// to. fromHeld and toHeld say whether each snapshot holds the scope: one that
// does not hold it differs, with null on its side. A row names no region: a
// region's row is the scope region with the cluster as its id, and the other
// scopes are no region's.
type compareRow struct {
	Scope    string `json:"scope"`
	ID       string `json:"id"`
	From     *int   `json:"from"`
	FromHeld bool   `json:"fromHeld"`
	To       *int   `json:"to"`
	ToHeld   bool   `json:"toHeld"`
}

// snapshotFile is one snapshot file of the folder.
type snapshotFile struct{ date, path, blob string }

// files lists the snapshot files of the years wanted, by date, and the date
// of the first snapshot of all ("" when there is none).
func (s *Snapshots) files(ctx context.Context, years map[string]bool) (map[string]snapshotFile, string, error) {
	scope := gitwrite.FleetEvidence(s.FQDN)
	dirs, err := s.Git.List(ctx, scope, FleetRepo, SnapshotDir(s.FQDN))
	if err != nil {
		return nil, "", err
	}
	var all []string
	for _, e := range dirs {
		if y := e.Path[strings.LastIndex(e.Path, "/")+1:]; e.IsDir && len(y) == 4 {
			all = append(all, y)
		}
	}
	sort.Strings(all)
	out, first := map[string]snapshotFile{}, ""
	for _, y := range all { // oldest first: a year not wanted is listed only while the first snapshot is not found
		if !years[y] && first != "" {
			continue
		}
		entries, err := s.Git.List(ctx, scope, FleetRepo, SnapshotDir(s.FQDN)+"/"+y)
		if err != nil {
			return nil, "", err
		}
		for _, e := range entries {
			name := e.Path[strings.LastIndex(e.Path, "/")+1:]
			date, ok := strings.CutSuffix(name, ".json")
			if _, perr := time.Parse(time.DateOnly, date); e.IsDir || !ok || perr != nil || date[:4] != y {
				continue
			}
			if first == "" || date < first {
				first = date
			}
			if years[y] {
				out[date] = snapshotFile{date: date, path: e.Path, blob: e.BlobSHA}
			}
		}
	}
	return out, first, nil
}

// read returns the snapshot of the file: the one held when its blob has not
// changed, with its commit named once CommitOf names it. The commit is asked
// when ask is true and no lookup of it failed in the last commitRetry; a
// lookup that fails leaves it unknown and answers failed, and the request
// then asks no other, so that a Gitea down costs one call per request.
func (s *Snapshots) read(ctx context.Context, f snapshotFile, ask bool) (h heldSnapshot, failed bool, err error) {
	s.mu.Lock()
	h, ok := s.cache[f.path]
	s.mu.Unlock()
	if !ok || h.blob != f.blob {
		b, blob, err := s.Git.Read(ctx, gitwrite.FleetEvidence(s.FQDN), FleetRepo, f.path)
		if err != nil {
			return h, false, err
		}
		h = heldSnapshot{blob: blob}
		if err := json.Unmarshal(b, &h.doc); err != nil {
			return h, false, errors.New(f.path + " is not a posture snapshot: " + err.Error())
		}
	}
	if h.commit == "" && s.CommitOf != nil && ask && s.now().Sub(h.failed) >= commitRetry {
		if c, err := s.CommitOf(ctx, f.path); err == nil {
			h.commit = c
		} else {
			h.failed, failed = s.now(), true
			s.log().Warn("compliance: the commit of a posture snapshot is not known; the history names none until a later read", "path", f.path, "err", err)
		}
	}
	s.mu.Lock()
	if s.cache == nil {
		s.cache = map[string]heldSnapshot{}
	}
	s.cache[f.path] = h
	s.mu.Unlock()
	return h, failed, nil
}

// pointOf is the scope (scope, id) in the snapshot h of the day date.
func pointOf(h heldSnapshot, date, scope, id, axis string) historyPoint {
	p := historyPoint{Date: date, Axes: map[string]*int{}}
	if h.commit != "" {
		c := h.commit
		p.Commit = &c
	}
	for _, sc := range h.doc.Scopes {
		if sc.Scope == scope && sc.ID == id {
			p.Held, p.Overall = true, sc.Overall
			for _, a := range sc.Axes {
				p.Axes[a.ID] = a.Value
			}
			p.Value = p.Axes[axis]
			break
		}
	}
	return p
}

// snapshotHoldsAxis tells whether a scope of the snapshot holds the axis: the axis
// is one the history knows even when the scope asked is in no snapshot.
func snapshotHoldsAxis(doc snapshotDoc, axis string) bool {
	for _, sc := range doc.Scopes {
		for _, a := range sc.Axes {
			if a.ID == axis {
				return true
			}
		}
	}
	return false
}

// compareOf lists the scopes whose overall differs between from and to, in the order of a snapshot.
func compareOf(from, to snapshotDoc) []compareRow {
	type key struct{ scope, id string }
	rows, at := []compareRow{}, map[key]int{}
	for _, sc := range from.Scopes {
		at[key{sc.Scope, sc.ID}] = len(rows)
		rows = append(rows, compareRow{Scope: sc.Scope, ID: sc.ID, From: sc.Overall, FromHeld: true})
	}
	for _, sc := range to.Scopes {
		i, ok := at[key{sc.Scope, sc.ID}]
		if !ok {
			i = len(rows)
			rows = append(rows, compareRow{Scope: sc.Scope, ID: sc.ID})
		}
		rows[i].To, rows[i].ToHeld = sc.Overall, true
	}
	out := []compareRow{}
	for _, r := range rows {
		if !r.FromHeld || !r.ToHeld || (r.From == nil) != (r.To == nil) || r.From != nil && *r.From != *r.To {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return snapshotOrder[a.Scope] < snapshotOrder[b.Scope] || snapshotOrder[a.Scope] == snapshotOrder[b.Scope] && a.ID < b.ID
	})
	return out
}

// dateParam reads ?<name>= as a day, "" when absent.
func dateParam(r *http.Request, name string) (string, error) {
	v := r.URL.Query().Get(name)
	if _, err := time.Parse(time.DateOnly, v); v != "" && err != nil {
		return "", badParameter{name, "a day written YYYY-MM-DD"}
	}
	return v, nil
}

// historyQuery is what route R16 reads besides the common query.
type historyQuery struct {
	scope, id string // the scope in the snapshots: a region is the scope region
	axis      string
	days      int
	from, to  string
}

func parseHistory(r *http.Request, q query) (historyQuery, error) {
	h := historyQuery{scope: q.scope, id: q.id, axis: r.URL.Query().Get("axis"), days: 30}
	switch {
	case q.scope == ScopeNamespace || q.scope == ScopeWorkload:
		return h, badParameter{"scope", "a snapshot holds the scopes sovereign, organization, environment and application"}
	case q.region != "" && q.scope != ScopeSovereign:
		return h, badParameter{"region", "a snapshot holds a region at the scope sovereign only"}
	case q.region != "":
		h.scope, h.id = ScopeRegion, q.region
	}
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxHistoryDays {
			return h, badParameter{"days", "an integer from 1 to " + strconv.Itoa(maxHistoryDays)}
		}
		h.days = n
	}
	var err error
	if h.from, err = dateParam(r, "from"); err != nil {
		return h, err
	}
	if h.to, err = dateParam(r, "to"); err != nil {
		return h, err
	}
	if (h.from == "") != (h.to == "") {
		return h, badParameter{"from", "from and to name the two snapshots to compare, both or neither"}
	}
	return h, nil
}

// R16 GET /history?axis=&days=30&from=&to=: the posture of the scope in the
// snapshot of each of the last days (today included), the days with no
// snapshot since the first one (gaps; today is never one), and with from
// and to the scopes whose overall differs between those two snapshots.
func (d Deps) history(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	s := d.Snapshots
	if s == nil || s.Git == nil || s.FQDN == "" {
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", "the commit library is not configured")
		return
	}
	q, err := parseQuery(r, t.regions())
	var h historyQuery
	if err == nil {
		h, err = parseHistory(r, q)
	}
	if err != nil {
		answer(w, err)
		return
	}
	today := s.now()
	start := today.AddDate(0, 0, 1-h.days)
	years := map[string]bool{}
	for day := start; !day.After(today); day = day.AddDate(0, 0, 1) {
		years[day.Format("2006")] = true
	}
	for _, day := range []string{h.from, h.to} {
		if day != "" {
			years[day[:4]] = true
		}
	}
	files, first, err := s.files(r.Context(), years)
	if err == nil && h.from != "" {
		for _, day := range []string{h.from, h.to} {
			if _, held := files[day]; !held {
				refuse(w, http.StatusNotFound, "snapshot-not-found", "no posture snapshot is committed for "+day)
				return
			}
		}
	}
	points, gaps, seen, ask := []historyPoint{}, []string{}, false, true
	for day := start; err == nil && !day.After(today); day = day.AddDate(0, 0, 1) {
		date := day.Format(time.DateOnly)
		f, held := files[date]
		if !held {
			if first != "" && date >= first && date < today.Format(time.DateOnly) {
				gaps = append(gaps, date)
			}
			continue
		}
		var hs heldSnapshot
		var failed bool
		if hs, failed, err = s.read(r.Context(), f, ask); err == nil {
			ask = ask && !failed
			seen = seen || snapshotHoldsAxis(hs.doc, h.axis)
			points = append(points, pointOf(hs, date, h.scope, h.id, h.axis))
		}
	}
	var compare []compareRow
	if err == nil && h.from != "" {
		var a, b heldSnapshot
		if a, _, err = s.read(r.Context(), files[h.from], false); err == nil {
			if b, _, err = s.read(r.Context(), files[h.to], false); err == nil {
				compare = compareOf(a.doc, b.doc)
				if org := OrganizationOf(r.Context()); org != "" {
					compare = orgCompare(t, org, compare)
				}
			}
		}
	}
	switch {
	case gitDown(err):
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", err.Error())
		return
	case err != nil:
		refuse(w, http.StatusInternalServerError, "internal", err.Error())
		return
	case h.axis != "" && len(points) > 0 && !seen:
		answer(w, badParameter{"axis", "no snapshot of the window holds the axis " + h.axis})
		return
	}
	var since *string
	if first != "" {
		since = &first
	}
	writeJSON(w, http.StatusOK, map[string]any{"scope": h.scope, "id": h.id, "axis": h.axis, "days": h.days,
		"window": map[string]string{"from": start.Format(time.DateOnly), "to": today.Format(time.DateOnly)},
		"first":  since, "points": points, "gaps": gaps, "compare": compare})
}

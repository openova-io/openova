package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// reviewRules is a rule file of two rules on what a pod session's terminal
// prints: a cleared shell history (medium) and a root shell (high).
const reviewRules = `schema: openova.io/access-review-rules/v1
rules:
- id: history-wiped
  title: Shell history cleared
  severity: medium
  kinds: [pod]
  match: {stream: keys, pattern: 'history\s+-c\b', anchor: command}
- id: root-shell
  title: Root shell opened
  severity: high
  kinds: [pod]
  match: {stream: terminal, pattern: 'sudo\s+-i\b', anchor: anywhere}
`

// reviewRig is an active rig (ready at t0+1m) whose session's review began.
func reviewRig(t *testing.T) *sessRig {
	t.Helper()
	rig := active(t, acmeNS())
	rules, err := review.Parse([]byte(reviewRules))
	if err != nil {
		t.Fatal(err)
	}
	rig.r.Ingest.Review = review.New(rules, func() time.Time { return rig.now })
	rig.r.Ingest.BeginReview(rig.session(t), accessv1.KindPod)
	return rig
}

// print stores one chunk of the session's terminal at the offset (from the
// start, t0+1m) given.
func (g *sessRig) print(t *testing.T, offset time.Duration, seq int, body string) {
	t.Helper()
	g.now = t0.Add(time.Minute + offset)
	if code := g.put("typescript-0", seq, body); code != 204 {
		t.Fatalf("chunk %d: %d", seq, code)
	}
}

// historyWiped is the finding of "$ history -c" printed two minutes in.
var historyWiped = accessv1.ReviewFinding{ID: "history-wiped-120", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 120,
	Clock: accessv1.ClockSession, Evidence: "terminal", Source: "rule", Excerpt: "$ history -c", Action: "none"}

// findingData is the data of the session_finding of the finding f, written out.
func findingData(id, rule, severity string, offset int, excerpt string) string {
	return fmt.Sprintf(`{"sessionUID":%q,"namespace":"acme","session":"s-1","subject":%q,"finding":{"id":%q,"ruleId":%q,"severity":%q,"offsetSeconds":%d,"clock":"session","evidence":"terminal","source":"rule","action":"none","excerpt":%q}}`,
		sessUID, subject, id, rule, severity, offset, excerpt)
}

// ids lists the envelope ids sent.
func ids(got []natsbus.CloudEvent) []string {
	out := []string{}
	for _, ce := range got {
		out = append(out, ce.ID)
	}
	return out
}

// TestSessionReview_Recorded: each finding is sent as session_finding, under
// the session's UID and the finding's id, and recorded in the status once
// acknowledged; the review is pending and its verdict the highest severity
// found, neither the first nor the last. The session stays Active; a later
// pass sends nothing again.
func TestSessionReview_Recorded(t *testing.T) {
	rig := reviewRig(t)
	rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
	rig.reconcile(t)
	rig.print(t, 3*time.Minute, 2, "$ sudo -i\r\n")
	rig.reconcile(t)
	rig.print(t, 4*time.Minute, 3, "# history -c\r\n")
	rig.reconcile(t)
	want := &accessv1.ReviewStatus{State: "pending", Verdict: "high", Findings: []accessv1.ReviewFinding{
		historyWiped,
		{ID: "root-shell-180", RuleID: "root-shell", Severity: "high", OffsetSeconds: 180, Clock: accessv1.ClockSession, Evidence: "terminal", Source: "rule", Excerpt: "$ sudo -i", Action: "none"},
		{ID: "history-wiped-240", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 240, Clock: accessv1.ClockSession, Evidence: "terminal", Source: "rule", Excerpt: "# history -c", Action: "none"},
	}}
	sent := []string{sessUID + "/finding/history-wiped-120", sessUID + "/finding/root-shell-180", sessUID + "/finding/history-wiped-240"}
	data := []string{findingData("history-wiped-120", "history-wiped", "medium", 120, "$ history -c"),
		findingData("root-shell-180", "root-shell", "high", 180, "$ sudo -i"), findingData("history-wiped-240", "history-wiped", "medium", 240, "# history -c")}
	check := func(when string) {
		t.Helper()
		s := rig.session(t).Status
		if !reflect.DeepEqual(s.Review, want) || s.Phase != accessv1.PhaseActive || s.EndReason != "" || !slices.Equal(ids(rig.ev.got), sent) {
			t.Fatalf("%s: phase %q, reason %q, review %+v, sent %v", when, s.Phase, s.EndReason, s.Review, ids(rig.ev.got))
		}
		for i, ce := range rig.ev.got {
			if ce.Type != "io.openova.catalyst.access.session_finding.v1" || string(ce.Data) != data[i] {
				t.Fatalf("%s: event %d is %s %s", when, i, ce.Type, ce.Data)
			}
		}
	}
	check("the findings")
	rig.now = rig.now.Add(time.Minute)
	rig.reconcile(t)
	check("a later pass")
}

// refuser refuses session_finding while on, and passes every other envelope.
type refuser struct {
	*sender
	on bool
}

func (r *refuser) SendCloudEvent(ctx context.Context, ce natsbus.CloudEvent) error {
	if r.on && strings.HasSuffix(ce.Type, ".session_finding.v1") {
		return errors.New("the stream did not acknowledge")
	}
	return r.sender.SendCloudEvent(ctx, ce)
}

// TestSessionReview_NotAcknowledged: a finding not acknowledged is not
// recorded and the pass fails, yet the end the same pass found is written.
// While it is refused the session stays Closing after its seal; once
// acknowledged it is recorded, under the same id, before session_closed, and
// the session is Closed with it. A Closed session's review is forgotten.
func TestSessionReview_NotAcknowledged(t *testing.T) {
	rig := reviewRig(t)
	rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
	refuse := &refuser{sender: rig.ev, on: true}
	rig.r.Events = refuse
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	_, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey})
	if s := rig.session(t).Status; err == nil || !strings.Contains(err.Error(), "session_finding") || s.Phase != accessv1.PhaseClosing || s.EndReason != "user" ||
		s.Review != nil || len(rig.ev.got) != 0 {
		t.Fatalf("refused while active: error %v, phase %q, reason %q, review %+v, sent %v", err, s.Phase, s.EndReason, s.Review, ids(rig.ev.got))
	}
	if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosing || s.Status.Review != nil || s.Status.Recording.State != accessv1.RecordingStreaming ||
		len(rig.ev.got) == 0 || slices.ContainsFunc(ids(rig.ev.got), func(id string) bool { return id != sessUID+"/sealed" }) {
		t.Fatalf("refused while closing: phase %q, review %+v, sent %v", s.Status.Phase, s.Status.Review, ids(rig.ev.got))
	}
	refuse.on = false
	s := rig.closing(t)
	got := ids(rig.ev.got)
	want := &accessv1.ReviewStatus{State: "pending", Verdict: "medium", Findings: []accessv1.ReviewFinding{historyWiped}}
	if s.Status.Phase != accessv1.PhaseClosed || !reflect.DeepEqual(s.Status.Review, want) || len(got) < 3 ||
		!slices.Equal(got[len(got)-3:], []string{sessUID + "/sealed", sessUID + "/finding/history-wiped-120", sessUID + "/user"}) ||
		string(rig.ev.got[len(got)-2].Data) != findingData("history-wiped-120", "history-wiped", "medium", 120, "$ history -c") {
		t.Fatalf("acknowledged: phase %q, review %+v, sent %v", s.Status.Phase, s.Status.Review, got)
	}
	if left := rig.r.Ingest.Review.Findings(s.UID); left != nil {
		t.Fatalf("a Closed session's review keeps %+v", left)
	}
}

// TestSessionReview_Full: a status holding the most findings it may takes no
// more, and none is sent; one a finding short of it takes the first of two
// new findings in one pass, sends only that one, and holds the most.
func TestSessionReview_Full(t *testing.T) {
	for _, held := range []int{50, 49} {
		rig := reviewRig(t)
		full := &accessv1.ReviewStatus{State: "pending", Verdict: "low"}
		for i := range held {
			full.Findings = append(full.Findings, accessv1.ReviewFinding{ID: fmt.Sprintf("old-%d", i), RuleID: "old", Severity: "low", OffsetSeconds: int64(i),
				Evidence: "terminal", Source: "rule", Action: "none"})
		}
		kept := (&accessv1.AccessSession{Status: accessv1.AccessSessionStatus{Review: full}}).DeepCopy().Status.Review
		rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) { o.(*accessv1.AccessSession).Status.Review = kept })
		rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
		rig.print(t, 3*time.Minute, 2, "$ sudo -i\r\n")
		rig.reconcile(t)
		want, sent := full, []string{}
		if held < 50 {
			want = (&accessv1.AccessSession{Status: accessv1.AccessSessionStatus{Review: full}}).DeepCopy().Status.Review
			want.Verdict, want.Findings = "medium", append(want.Findings, historyWiped)
			sent = []string{sessUID + "/finding/history-wiped-120"}
		}
		if s := rig.session(t).Status; !reflect.DeepEqual(s.Review, want) || !slices.Equal(ids(rig.ev.got), sent) {
			t.Fatalf("%d held: %d findings, verdict %q, sent %v", held, len(s.Review.Findings), s.Review.Verdict, ids(rig.ev.got))
		}
	}
}

// TestSessionReview_FullOfModel: at the cap a rule's finding takes the place
// of the OLDEST finding a model added, is sent, and the verdict is computed
// again over what is held (the dropped high model finding no longer counts);
// once no model finding is held the next rule finding is not recorded and not
// sent, as with a status full of rule findings.
func TestSessionReview_FullOfModel(t *testing.T) {
	for _, c := range []struct {
		name   string
		models map[int]string // the index of each model finding and its severity
		lines  int
	}{
		{"two model findings", map[int]string{7: "high", 30: "low"}, 1},
		{"one model finding, two rule findings", map[int]string{7: "low"}, 2},
	} {
		rig := reviewRig(t)
		full := &accessv1.ReviewStatus{State: "pending", Verdict: "high"}
		for i := range accessv1.MaxFindings {
			f := accessv1.ReviewFinding{ID: fmt.Sprintf("old-%d", i), RuleID: "old", Severity: "low", OffsetSeconds: int64(i), Clock: accessv1.ClockSession,
				Evidence: "terminal", Source: "rule", Action: "none"}
			if sev, ok := c.models[i]; ok {
				f = accessv1.ReviewFinding{ID: fmt.Sprintf("model-%d", i), RuleID: broker.ModelRuleID, Severity: sev, OffsetSeconds: int64(i),
					Clock: accessv1.ClockRecording, Evidence: "terminal", Source: "model", Action: "none"}
			}
			full.Findings = append(full.Findings, f)
		}
		kept := (&accessv1.AccessSession{Status: accessv1.AccessSessionStatus{Review: full}}).DeepCopy().Status.Review
		rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) { o.(*accessv1.AccessSession).Status.Review = kept })
		rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
		if c.lines > 1 {
			rig.print(t, 3*time.Minute, 2, "$ sudo -i\r\n")
		}
		rig.reconcile(t)
		want := (&accessv1.AccessSession{Status: accessv1.AccessSessionStatus{Review: full}}).DeepCopy().Status.Review
		want.Verdict, want.Findings = "medium", append(slices.Delete(want.Findings, 7, 8), historyWiped)
		if s := rig.session(t).Status; !reflect.DeepEqual(s.Review, want) || !slices.Equal(ids(rig.ev.got), []string{sessUID + "/finding/history-wiped-120"}) {
			t.Fatalf("%s: %d findings, verdict %q, model-7 held %v, model-30 held %v, sent %v", c.name, len(s.Review.Findings), s.Review.Verdict,
				slices.ContainsFunc(s.Review.Findings, func(f accessv1.ReviewFinding) bool { return f.ID == "model-7" }),
				slices.ContainsFunc(s.Review.Findings, func(f accessv1.ReviewFinding) bool { return f.ID == "model-30" }), ids(rig.ev.got))
		}
	}
}

// TestSessionReview_NotReviewed: a session whose review did not begin, and a
// session whose target is switched to review mode off once it began, record
// no review and send nothing; the switched session's review is dropped.
func TestSessionReview_NotReviewed(t *testing.T) {
	for _, off := range []bool{false, true} {
		var rig *sessRig
		if off {
			rig = reviewRig(t)
			rig.update(t, &accessv1.AccessTarget{}, types.NamespacedName{Namespace: "acme", Name: "shell"}, func(o client.Object) {
				o.(*accessv1.AccessTarget).Spec.Policy.Review.Mode = accessv1.ReviewOff
			})
		} else {
			rig = active(t, acmeNS())
			parsed, err := review.Parse([]byte(reviewRules))
			if err != nil {
				t.Fatal(err)
			}
			rig.r.Ingest.Review = review.New(parsed, func() time.Time { return rig.now })
		}
		rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
		rig.reconcile(t)
		if s := rig.session(t).Status; s.Review != nil || len(rig.ev.got) != 0 || s.Phase != accessv1.PhaseActive {
			t.Fatalf("off %v: phase %q, review %+v, sent %v", off, s.Phase, s.Review, ids(rig.ev.got))
		}
		if rig.print(t, 3*time.Minute, 2, "$ history -c\r\n"); rig.r.Ingest.Review.Findings(sessUID) != nil {
			t.Fatalf("off %v: the review is kept: %+v", off, rig.r.Ingest.Review.Findings(sessUID))
		}
	}
}

// keysRig is an active rig whose session's keys are recorded, whose target's
// review mode is mode, and whose review began.
func keysRig(t *testing.T, mode string, change func(*accessv1.AccessSession)) *sessRig {
	t.Helper()
	rig := active(t, acmeNS())
	rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) {
		s := o.(*accessv1.AccessSession)
		s.Spec.Controls.Keystrokes = true
		if change != nil {
			change(s)
		}
	})
	rig.update(t, &accessv1.AccessTarget{}, types.NamespacedName{Namespace: "acme", Name: "shell"}, func(o client.Object) {
		o.(*accessv1.AccessTarget).Spec.Policy.Review.Mode = mode
	})
	rules, err := review.Parse([]byte(reviewRules))
	if err != nil {
		t.Fatal(err)
	}
	rig.r.Ingest.Review = review.New(rules, func() time.Time { return rig.now })
	rig.r.Ingest.BeginReview(rig.session(t), accessv1.KindPod)
	return rig
}

// typeLine types the line and Return at the offset (from the start, t0+1m)
// given, as the session's browser sends them.
func (g *sessRig) typeLine(t *testing.T, offset time.Duration, line string) {
	t.Helper()
	g.now = t0.Add(time.Minute + offset)
	s := g.session(t)
	for _, r := range line {
		g.r.Ingest.Key(s, int(r), true)
		g.r.Ingest.Key(s, int(r), false)
	}
	g.r.Ingest.Key(s, 0xff0d, true) // Return
}

// actionOf is the action and the clock the session_finding sent last carries.
func actionOf(t *testing.T, got []natsbus.CloudEvent) (string, string) {
	t.Helper()
	if len(got) == 0 {
		return "", ""
	}
	var d events.SessionFinding
	if err := json.Unmarshal(got[len(got)-1].Data, &d); err != nil {
		t.Fatal(err)
	}
	return d.Finding.Action, d.Finding.Clock
}

// TestSessionReview_Acts: a rule's finding on typed keys, on a target in
// enforce mode, of a rule whose action is hold, matched within ten seconds
// while the session is Active and not break-glass, records and sends hold and
// ends the session with the reason review. Each other case records and sends
// none and the session stays Active: advisory mode, the same line only
// printed, a pass more than ten seconds after the match, break-glass. A typed
// line of a rule without an action (root-shell reads the terminal only) makes
// no finding at all.
func TestSessionReview_Acts(t *testing.T) {
	breakGlass := func(s *accessv1.AccessSession) {
		s.Spec.GrantRef, s.Spec.BreakGlass = nil, &accessv1.BreakGlass{Reason: "the database is down"}
	}
	// A session that names no grant counts as break-glass even without the
	// break-glass record: a finding on it takes no action.
	noGrant := func(s *accessv1.AccessSession) { s.Spec.GrantRef, s.Spec.BreakGlass = nil, nil }
	for _, c := range []struct {
		name     string
		mode     string
		change   func(*accessv1.AccessSession)
		printed  bool
		late     time.Duration
		action   string
		evidence string
	}{
		{"enforced", accessv1.ReviewEnforce, nil, false, 0, review.ActionHold, review.EvidenceTyped},
		{"at the edge of the window", accessv1.ReviewEnforce, nil, false, review.LiveWindow, review.ActionHold, review.EvidenceTyped},
		{"advisory", accessv1.ReviewAdvisory, nil, false, 0, review.ActionNone, review.EvidenceTyped},
		{"printed, not typed", accessv1.ReviewEnforce, nil, true, 0, review.ActionNone, review.EvidenceTerminal},
		{"a pass after the window", accessv1.ReviewEnforce, nil, false, review.LiveWindow + time.Second, review.ActionNone, review.EvidenceTyped},
		{"break-glass", accessv1.ReviewEnforce, breakGlass, false, 0, review.ActionNone, review.EvidenceTyped},
		{"no grant, no break-glass record", accessv1.ReviewEnforce, noGrant, false, 0, review.ActionNone, review.EvidenceTyped},
	} {
		rig := keysRig(t, c.mode, c.change)
		if c.printed {
			rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
		} else {
			rig.typeLine(t, 2*time.Minute, "history -c")
		}
		rig.now = rig.now.Add(c.late)
		rig.reconcile(t)
		s := rig.session(t).Status
		phase, reason := accessv1.PhaseActive, ""
		if c.action != review.ActionNone {
			phase, reason = accessv1.PhaseClosing, review.EndReason
		}
		action, clock := actionOf(t, rig.ev.got)
		if s.Review == nil || len(s.Review.Findings) != 1 || s.Review.Findings[0].Action != c.action || s.Review.Findings[0].Evidence != c.evidence ||
			s.Review.Findings[0].Clock != accessv1.ClockSession || action != c.action || clock != accessv1.ClockSession || s.Phase != phase || s.EndReason != reason {
			t.Fatalf("%s: phase %q, reason %q, review %+v, sent action %q clock %q", c.name, s.Phase, s.EndReason, s.Review, action, clock)
		}
	}
	rig := keysRig(t, accessv1.ReviewEnforce, nil)
	rig.typeLine(t, 2*time.Minute, "sudo -i")
	rig.reconcile(t)
	if s := rig.session(t).Status; s.Review != nil || s.Phase != accessv1.PhaseActive || len(rig.ev.got) != 0 {
		t.Fatalf("a typed line of a terminal rule: phase %q, review %+v, sent %v", s.Phase, s.Review, ids(rig.ev.got))
	}
}

// TestSessionReview_ActionKept: a pass whose status write fails after the
// finding's session_finding went out leaves the finding unrecorded; the next
// pass, though it runs past the ten seconds, sends and records the same
// action under the same id, and ends the session. Once the session ended the
// kept decision is dropped.
func TestSessionReview_ActionKept(t *testing.T) {
	rig := keysRig(t, accessv1.ReviewEnforce, nil)
	rig.typeLine(t, 2*time.Minute, "history -c")
	refused := false
	rig.r.Client = interceptor.NewClient(rig.c, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, o client.Object, opts ...client.SubResourceUpdateOption) error {
			if !refused {
				refused = true
				return errors.New("the API server is away")
			}
			return c.SubResource(sub).Update(ctx, o, opts...)
		},
	})
	if _, err := rig.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: sessKey}); err == nil {
		t.Fatal("a refused status write did not fail the pass")
	}
	if s := rig.session(t).Status; s.Review != nil || s.Phase != accessv1.PhaseActive {
		t.Fatalf("refused: phase %q, review %+v", s.Phase, s.Review)
	}
	rig.now = rig.now.Add(time.Minute)
	rig.reconcile(t)
	s := rig.session(t).Status
	action, _ := actionOf(t, rig.ev.got)
	if s.Review == nil || len(s.Review.Findings) != 1 || s.Review.Findings[0].Action != review.ActionHold || s.Phase != accessv1.PhaseClosing ||
		s.EndReason != review.EndReason || action != review.ActionHold ||
		!slices.Equal(ids(rig.ev.got), []string{sessUID + "/finding/history-wiped-120", sessUID + "/finding/history-wiped-120"}) {
		t.Fatalf("again: phase %q, reason %q, review %+v, sent %v", s.Phase, s.EndReason, s.Review, ids(rig.ev.got))
	}
	if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosed {
		t.Fatalf("closing: phase %q", s.Status.Phase)
	}
	if _, kept := rig.r.Signals.Decided(sessUID + "/history-wiped-120"); kept {
		t.Fatal("the decision of an ended session is kept")
	}
}

// TestSessionReview_KeptUntilDisposed: a Closed session past the TTL whose
// finding waits for a disposition is not deleted; once the finding is
// disposed it is.
func TestSessionReview_KeptUntilDisposed(t *testing.T) {
	rig := reviewRig(t)
	rig.print(t, 2*time.Minute, 1, "$ history -c\r\n")
	rig.r.Signals.Post(rig.session(t), func(s *broker.Signal) { s.Closed, s.Reason = true, "user" })
	rig.reconcile(t)
	if s := rig.closing(t); s.Status.Phase != accessv1.PhaseClosed || s.Status.Review == nil {
		t.Fatalf("closed: phase %q, review %+v", s.Status.Phase, s.Status.Review)
	}
	rig.now = rig.now.Add(rig.r.TTL + time.Hour)
	if res := rig.reconcile(t); res.RequeueAfter != 0 {
		t.Fatalf("a session waiting for a disposition is woken after %v", res.RequeueAfter)
	}
	if err := rig.c.Get(context.Background(), sessKey, &accessv1.AccessSession{}); err != nil {
		t.Fatalf("a session past the TTL with a finding not disposed was deleted: %v", err)
	}
	rig.update(t, &accessv1.AccessSession{}, sessKey, func(o client.Object) {
		o.(*accessv1.AccessSession).Status.Review.Findings[0].Disposition = &accessv1.FindingDisposition{By: approver, At: metav1.NewTime(rig.now), Decision: "dismissed"}
	})
	rig.reconcile(t)
	if err := rig.c.Get(context.Background(), sessKey, &accessv1.AccessSession{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a disposed session past the TTL was kept: %v", err)
	}
}

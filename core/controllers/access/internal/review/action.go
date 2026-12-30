package review

import (
	"time"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// The automated actions a finding may record, besides ActionNone.
const (
	// ActionEndSession ends the session.
	ActionEndSession = "end-session"
	// ActionHold ends the session and suspends every grant its subject holds
	// in the session's namespace, in one commit.
	ActionHold = "hold"
	// EndReason is the end reason of a session a finding ended.
	EndReason = "review"
	// LiveWindow is how long after the moment it names a finding still counts
	// as a live match: a later one (a finding the matcher reached late, or a
	// model's) acts on nothing.
	LiveWindow = 10 * time.Second
)

// actions is the action of each rule that has one; every other rule's is
// ActionNone. The rule file carries no action, so an action is added only
// here, in reviewed code.
var actions = map[string]string{
	"history-wiped":          ActionHold,
	"log-cleared":            ActionHold,
	"security-agent-stopped": ActionHold,
	"reverse-shell":          ActionEndSession,
}

// ActionOf is the action of a rule: ActionEndSession, ActionHold or ActionNone.
func ActionOf(ruleID string) string {
	if a, ok := actions[ruleID]; ok {
		return a
	}
	return ActionNone
}

// Bar is everything the decision on one finding reads.
type Bar struct {
	// Mode is the target's policy.review.mode.
	Mode string
	// Source, Evidence and RuleID are the finding's.
	Source   string
	Evidence string
	RuleID   string
	// Phase and BreakGlass are the session's: its status.phase, and whether
	// it was opened by break-glass (or without a grant).
	Phase      string
	BreakGlass bool
	// StartedAt is the session's status.startedAt, OffsetSeconds the
	// finding's offset from it, and Now the time of the decision.
	StartedAt     time.Time
	OffsetSeconds int64
	Now           time.Time
}

// Decide is the action a finding takes: its rule's action when all six
// conditions hold, ActionNone otherwise. The conditions are that the target's
// review is enforced, the finding is a rule's, it rests on the typed keys, its
// rule has an action, the session is active and not break-glass, and the
// moment it names is at most LiveWindow before now.
func Decide(b Bar) string {
	action := ActionOf(b.RuleID)
	switch {
	case b.Mode != accessv1.ReviewEnforce,
		b.Source != SourceRule,
		b.Evidence != EvidenceTyped,
		action == ActionNone,
		b.Phase != accessv1.PhaseActive || b.BreakGlass,
		!live(b):
		return ActionNone
	}
	return action
}

// live reports whether the moment a finding names is at most LiveWindow
// before now; a session without a start has no such moment.
func live(b Bar) bool {
	if b.StartedAt.IsZero() || b.OffsetSeconds < 0 {
		return false
	}
	return b.Now.Sub(b.StartedAt.Add(time.Duration(b.OffsetSeconds)*time.Second)) <= LiveWindow
}

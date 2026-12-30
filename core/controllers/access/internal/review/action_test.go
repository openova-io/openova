package review

import (
	"testing"
	"time"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// TestDecide walks all 64 combinations of the six conditions: a finding acts
// only when every one holds, and then with its rule's action. A failing
// session condition is tried both ways it fails: not active, and break-glass.
func TestDecide(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	names := [6]string{"enforce", "rule", "keys", "rule has an action", "active, not break-glass", "live"}
	for bits := range 64 {
		holds := func(i int) bool { return bits&(1<<i) != 0 }
		for _, sessionFails := range []string{"not active", "break-glass"} {
			b := Bar{Mode: accessv1.ReviewAdvisory, Source: "model", Evidence: EvidenceTerminal, RuleID: "root-shell",
				Phase: accessv1.PhaseActive, StartedAt: started, OffsetSeconds: 30, Now: started.Add(30*time.Second + LiveWindow + time.Second)}
			if holds(0) {
				b.Mode = accessv1.ReviewEnforce
			}
			if holds(1) {
				b.Source = SourceRule
			}
			if holds(2) {
				b.Evidence = EvidenceTyped
			}
			if holds(3) {
				b.RuleID = "history-wiped"
			}
			if !holds(4) {
				if sessionFails == "not active" {
					b.Phase = accessv1.PhaseClosing
				} else {
					b.BreakGlass = true
				}
			}
			if holds(5) {
				b.Now = started.Add(30*time.Second + LiveWindow)
			}
			want := ActionNone
			if bits == 63 {
				want = ActionHold
			}
			if got := Decide(b); got != want {
				var held []string
				for i, n := range names {
					if holds(i) {
						held = append(held, n)
					}
				}
				t.Errorf("holding %v (%s when the session fails): got %q, want %q", held, sessionFails, got, want)
			}
		}
	}
}

// TestDecideEdges pins what the table does not: each rule's action, the
// window's edge, a session without a start and the advisory default.
func TestDecideEdges(t *testing.T) {
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	bar := func(mut func(*Bar)) Bar {
		b := Bar{Mode: accessv1.ReviewEnforce, Source: SourceRule, Evidence: EvidenceTyped, RuleID: "history-wiped",
			Phase: accessv1.PhaseActive, StartedAt: started, OffsetSeconds: 5, Now: started.Add(6 * time.Second)}
		mut(&b)
		return b
	}
	cases := map[string]struct {
		b    Bar
		want string
	}{
		"history wiped holds":           {bar(func(*Bar) {}), ActionHold},
		"log cleared holds":             {bar(func(b *Bar) { b.RuleID = "log-cleared" }), ActionHold},
		"a stopped agent holds":         {bar(func(b *Bar) { b.RuleID = "security-agent-stopped" }), ActionHold},
		"a reverse shell ends":          {bar(func(b *Bar) { b.RuleID = "reverse-shell" }), ActionEndSession},
		"a dumped credential records":   {bar(func(b *Bar) { b.RuleID = "credentials-dumped" }), ActionNone},
		"an unknown rule records":       {bar(func(b *Bar) { b.RuleID = "no-such-rule" }), ActionNone},
		"the window's last second acts": {bar(func(b *Bar) { b.Now = started.Add(5*time.Second + LiveWindow) }), ActionHold},
		"one past the window records":   {bar(func(b *Bar) { b.Now = started.Add(5*time.Second + LiveWindow + time.Nanosecond) }), ActionNone},
		"no start records":              {bar(func(b *Bar) { b.StartedAt = time.Time{} }), ActionNone},
		"a negative offset records":     {bar(func(b *Bar) { b.OffsetSeconds = -1 }), ActionNone},
		"the default mode records":      {bar(func(b *Bar) { b.Mode = "" }), ActionNone},
		"advisory records":              {bar(func(b *Bar) { b.Mode = accessv1.ReviewAdvisory }), ActionNone},
		"a starting session records":    {bar(func(b *Bar) { b.Phase = accessv1.PhaseStarting }), ActionNone},
	}
	for name, c := range cases {
		if got := Decide(c.b); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
	for rule, want := range map[string]string{"history-wiped": ActionHold, "reverse-shell": ActionEndSession, "tool-downloaded": ActionNone} {
		if got := ActionOf(rule); got != want {
			t.Errorf("ActionOf(%s) = %q, want %q", rule, got, want)
		}
	}
}

package rotation

import (
	"fmt"
	"regexp"
	"time"
)

// Measured is what was measured of a cloud before a Sovereign may end a key
// there: spec.identity.ownKey.measured of the pack's profile. MeasureCloud
// finds the values; no value of it is ever a guess.
type Measured struct {
	// Day is the day of the measurement in UTC, YYYY-MM-DD.
	Day string `json:"day"`
	// Caller says whether the identity service lets a caller make and end a key
	// of its own.
	Caller bool `json:"caller"`
	// OffAnswer and DeletedAnswer are what the cloud answers to a key that is
	// switched off and to one that is deleted: "<status> <the cloud's code>".
	OffAnswer     string `json:"offAnswer,omitempty"`
	DeletedAnswer string `json:"deletedAnswer,omitempty"`
	// LastUseDelaySeconds is how late the cloud reports a use of a key at most,
	// LastUseRoundingSeconds how much earlier than the use the reported time is.
	LastUseDelaySeconds    int64 `json:"lastUseDelaySeconds,omitempty"`
	LastUseRoundingSeconds int64 `json:"lastUseRoundingSeconds,omitempty"`
}

// refusal is an answer that can say that a key is refused: a status alone does
// not, a proxy on the way answers with one too.
var refusal = regexp.MustCompile(`^(401|403) [A-Za-z0-9._-]{1,64}$`)

// Why says why m does not allow to end a key now, "" when it does. A record that
// lacks a value, or that names a day to come, is none.
func (m *Measured) Why(now time.Time) string {
	if m == nil {
		return "how this cloud behaves with a key that is ended was not measured yet"
	}
	day, err := time.Parse(time.DateOnly, m.Day)
	switch {
	case err != nil:
		return "the record of the measurement names no day"
	case day.After(now):
		return "the record of the measurement names a day that has not come"
	case !m.Caller:
		return "the measurement found that a caller cannot end a key of its own on this cloud"
	case !refusal.MatchString(m.OffAnswer) || !refusal.MatchString(m.DeletedAnswer):
		return "the record of the measurement does not hold the cloud's answers to an ended key"
	case m.LastUseDelaySeconds < 1 || m.LastUseRoundingSeconds < 1:
		return "the record of the measurement does not hold how late the cloud reports the last use of a key"
	}
	return ""
}

// Refuses says whether answer is one that the cloud gave to an ended key when it
// was measured.
func (m *Measured) Refuses(answer string) bool {
	return m != nil && refusal.MatchString(answer) && (answer == m.OffAnswer || answer == m.DeletedAnswer)
}

// Delay is how late a use may be reported, Rounding how much earlier than the
// use the reported time may be.
func (m *Measured) Delay() time.Duration { return time.Duration(m.LastUseDelaySeconds) * time.Second }
func (m *Measured) Rounding() time.Duration {
	return time.Duration(m.LastUseRoundingSeconds) * time.Second
}

// Line is the value for the pack's profile, one line of YAML.
func (m *Measured) Line() string {
	if !m.Caller {
		return fmt.Sprintf("measured: {day: %q, caller: false}", m.Day)
	}
	return fmt.Sprintf("measured: {day: %q, caller: true, offAnswer: %q, deletedAnswer: %q, lastUseDelaySeconds: %d, lastUseRoundingSeconds: %d}",
		m.Day, m.OffAnswer, m.DeletedAnswer, m.LastUseDelaySeconds, m.LastUseRoundingSeconds)
}

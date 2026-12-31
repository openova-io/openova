package rotation

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// RecordVersion is the form of a record that names where and how it was
// measured. A record without a version is of the form before it, which named
// neither.
const RecordVersion = 2

// Calls are the kinds of call that a Sovereign's key is used for: the identity
// service, the machines of a region, and the object storage. The delay of the
// last use is measured with each of them, because nothing says that a cloud
// reports the use of a key at each of its services after the same time.
var Calls = []string{"identity", "machines", "storage"}

// Measured is what was measured of a cloud before a Sovereign may end a key
// there: spec.identity.ownKey.measured of the pack's profile. MeasureCloud
// finds the values; no value of it is ever a guess.
type Measured struct {
	// Version is the form of the record, RecordVersion.
	Version int `json:"version,omitempty"`
	// Pack is the provider pack, Address the address of the cloud's identity
	// service, as the pack's adapter names it for the measured key.
	Pack    string `json:"pack,omitempty"`
	Address string `json:"address,omitempty"`
	// Day is the day of the measurement in UTC, YYYY-MM-DD.
	Day string `json:"day"`
	// Caller says whether the identity service lets a caller make and end a key
	// of its own.
	Caller bool `json:"caller"`
	// Calls are the kinds of call with which the last use was measured.
	Calls []string `json:"calls,omitempty"`
	// OffAnswer and DeletedAnswer are what the cloud answers to a key that is
	// switched off and to one that is deleted: "<status> <the cloud's code>".
	OffAnswer     string `json:"offAnswer,omitempty"`
	DeletedAnswer string `json:"deletedAnswer,omitempty"`
	// LastUseDelaySeconds is how late the cloud reports a use of a key at most,
	// LastUseRoundingSeconds how much earlier than the use the reported time is.
	// Each is the largest value of any kind of call.
	LastUseDelaySeconds    int64 `json:"lastUseDelaySeconds,omitempty"`
	LastUseRoundingSeconds int64 `json:"lastUseRoundingSeconds,omitempty"`
}

// refusal is an answer that can say that a key is refused: a status alone does
// not, a proxy on the way answers with one too.
var refusal = regexp.MustCompile(`^(401|403) [A-Za-z0-9._-]{1,64}$`)

// Why says why m does not allow to end a key now on the cloud of pack whose
// identity service is at address, "" when it does. A record that lacks a value,
// that names a day to come, or that was made with another pack or at another
// address, is none.
func (m *Measured) Why(now time.Time, pack, address string) string {
	if m == nil {
		return "how this cloud behaves with a key that is ended was not measured yet"
	}
	day, err := time.Parse(time.DateOnly, m.Day)
	switch {
	case m.Version == 0:
		return "the record of the measurement has the older form, which does not name the cloud it was made on; the cloud is to be measured again"
	case m.Version != RecordVersion:
		return fmt.Sprintf("the record of the measurement has the form %d, which this release does not know", m.Version)
	case m.Pack == "" || m.Pack != pack:
		return fmt.Sprintf("the record of the measurement was made with the pack %q, and this cloud has the pack %q", m.Pack, pack)
	case m.Address == "" || m.Address != address:
		return fmt.Sprintf("the record of the measurement was made at the identity address %q, and this cloud has another one", m.Address)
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
	for _, c := range Calls {
		if !slices.Contains(m.Calls, c) {
			return "the record of the measurement does not hold how late the cloud reports a call of the kind " + c
		}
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
	head := fmt.Sprintf("measured: {version: %d, pack: %q, address: %q, day: %q, caller: %t", m.Version, m.Pack, m.Address, m.Day, m.Caller)
	if !m.Caller {
		return head + "}"
	}
	return head + fmt.Sprintf(", calls: [%s], offAnswer: %q, deletedAnswer: %q, lastUseDelaySeconds: %d, lastUseRoundingSeconds: %d}",
		strings.Join(m.Calls, ", "), m.OffAnswer, m.DeletedAnswer, m.LastUseDelaySeconds, m.LastUseRoundingSeconds)
}

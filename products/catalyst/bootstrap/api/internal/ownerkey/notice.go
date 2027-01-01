package ownerkey

import (
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Keys of the cutover status ConfigMap that the replacement of the cloud key
// writes (core/cmd/sovereign-ops). This package only reads them.
const (
	stateKey           = "cloudKey.state"
	sharedKey          = "cloudKey.shared"
	noticeKey          = "cloudKey.notice"
	replacedAtKey      = "cloudKey.replacedAt"
	disabledAtKey      = "cloudKey.firstKeyDisabledAt"
	firstKeyEndedAtKey = "cloudKey.firstKeyEndedAt"
	fingerprintsKey    = "cloudKey.fingerprints"
)

// States of the cloud key that this package judges by.
const (
	stateReplacing = "replacing"
	stateDisabled  = "disabled" // the old key is switched off and not yet deleted
	stateSettled   = "settled"
)

// The two keys that a mark or a fingerprint speaks of.
const (
	keyCurrent = "current"
	keyOld     = "old"
)

// ReasonPivotFailed is a reason of the answer alone, no status ever holds it:
// the cutover ended at the step that takes the cloud key, and a key entered now
// is the first one the step tries when it runs again.
const ReasonPivotFailed = "pivot-failed"

// act says what the owner can do about one reason of the notice.
type act struct {
	takesKey bool // the form for a new key is part of the notice
	endsKey  bool // every reader runs on the new key: only the end of the old one is missing
	asksUse  bool // the owner can say that nothing else uses the old key; the Sovereign then ends it
}

// acts holds every reason the replacement writes. A reason that is not here is
// shown with its detail and "Check now", and asks for nothing else.
var acts = map[string]act{
	"shared-key":            {takesKey: true},
	"no-api":                {takesKey: true},
	"unsuitable-identity":   {takesKey: true},
	"right-missing":         {takesKey: true},
	"limit-reached":         {takesKey: true},
	"unconfirmed-key":       {takesKey: true},
	"new-key-refused":       {takesKey: true},
	"no-key-accepted":       {takesKey: true},
	"reader-held":           {},
	"still-used":            {},
	"use-unreadable":        {asksUse: true},
	"cloud-not-measured":    {},
	"end-refused":           {endsKey: true},
	"first-key-still-valid": {endsKey: true},
}

// prints is the JSON of cloudKey.fingerprints.
type prints struct {
	Current string `json:"current"`
	Old     string `json:"old"`
}

func printsOf(status map[string]string) prints {
	var p prints
	if !parse(status[fingerprintsKey], &p) {
		return prints{}
	}
	return prints{p.of(keyCurrent), p.of(keyOld)}
}

// of answers the fingerprint of the named key, "" when there is no whole one.
func (p prints) of(key string) string {
	print := map[string]string{keyCurrent: p.Current, keyOld: p.Old}[key]
	if !fingerprint.MatchString(print) {
		return ""
	}
	return print
}

var fingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)

var fieldName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Pages is where the owner makes a key at the cloud, as the variables document
// or the pack says it; unchecked.
type Pages struct {
	AccessKeys string
	SignIn     string
	Steps      []string
}

// record is the JSON of cloudKey.notice.
type record struct {
	Reason    string   `json:"reason"`
	Provider  string   `json:"provider"`
	Fields    []string `json:"fields"`
	KeyIDEnd  string   `json:"keyIdEnd"`
	Since     string   `json:"since"`
	CheckedAt string   `json:"checkedAt"`
	Detail    string   `json:"detail"`
}

// Notice is what the console shows the owner. What the owner can do is judged
// here, once, so that no surface decides for itself.
type Notice struct {
	record
	TakesKey        bool `json:"takesKey"`
	MayDeleteOldKey bool `json:"mayDeleteOldKey"`
	// CanConfirmUnused: the owner can say that nothing else uses the old key.
	CanConfirmUnused bool `json:"canConfirmUnused"`
	// Fingerprint names the old key for that word; it stands only beside it.
	Fingerprint string `json:"fingerprint,omitempty"`
	// KeepOldKey: the old key is marked as shared, or its mark cannot be read.
	KeepOldKey bool `json:"keepOldKey"`
	// EarlierKey: the notice speaks of a key that was left before, not of the old
	// key of the status. Nothing about it is offered.
	EarlierKey    bool     `json:"earlierKey"`
	AccessKeysURL string   `json:"accessKeysURL,omitempty"`
	SignInURL     string   `json:"signInURL,omitempty"`
	Steps         []string `json:"steps"`
}

// KeyView is the answer of GET /api/v1/sovereign/cloud-key.
type KeyView struct {
	State              string `json:"state"`
	Shared             bool   `json:"shared"`
	ReplacedAt         string `json:"replacedAt,omitempty"`
	FirstKeyDisabledAt string `json:"firstKeyDisabledAt,omitempty"`
	FirstKeyEndedAt    string `json:"firstKeyEndedAt,omitempty"`
	// CanMarkShared names the keys (current, old) that the owner can still mark
	// as used by something else.
	CanMarkShared []string `json:"canMarkShared"`
	Notice        *Notice  `json:"notice,omitempty"`
	// Enter says which key the owner can enter though no notice asks for one.
	Enter *Request `json:"enter,omitempty"`
	// Waiting is a key that was entered and that the Sovereign has not taken yet.
	Waiting *Waiting `json:"waiting,omitempty"`
}

// Waiting says since when an entered key waits and, while the old key is
// switched off, when that one is deleted at the earliest.
type Waiting struct {
	Since string `json:"since"`
	Until string `json:"until,omitempty"`
}

// offTime is the least time a switched-off key waits for its end (ADR-0060).
const offTime = 7 * 24 * time.Hour

// waitingOf reads of the entry of an entered key its time and its fingerprint
// and nothing else. The key in use does not wait: its entry is only not removed yet.
func waitingOf(held map[string]any, status map[string]string) *Waiting {
	print, _ := held["fingerprint"].(string)
	if len(held) == 0 || print != "" && print == printsOf(status).Current {
		return nil
	}
	w := &Waiting{}
	w.Since, _ = held["storedAt"].(string)
	if off, err := time.Parse(time.RFC3339, status[disabledAtKey]); err == nil && status[stateKey] == stateDisabled {
		w.Until = off.Add(offTime).UTC().Format(time.RFC3339)
	}
	return w
}

// KeyViewOf reads the state of the cloud key from a cutover status. Whatever
// is not exactly "false" is a shared key. A notice can stand beside any state;
// one that does not parse, or whose cloud is no name, is left out.
func KeyViewOf(status map[string]string) KeyView {
	v := KeyView{
		State: status[stateKey], Shared: status[sharedKey] != "false",
		ReplacedAt: status[replacedAtKey], FirstKeyEndedAt: status[firstKeyEndedAtKey],
	}
	if v.State == stateDisabled {
		v.FirstKeyDisabledAt = status[disabledAtKey]
	}
	v.Notice = noticeOf(status, v)
	v.CanMarkShared = canMark(status, v)
	return v
}

// canMark: a key that is marked already, or has ended, has no mark to set.
func canMark(status map[string]string, v KeyView) []string {
	can, known := []string{}, printsOf(status)
	if known.Current != "" && !v.Shared {
		can = append(can, keyCurrent)
	}
	leftAlone := v.Notice != nil && v.Notice.Reason == "shared-key"
	if known.Old != "" && !leftAlone && (v.State == stateDisabled || v.State != stateSettled && v.FirstKeyEndedAt == "") {
		can = append(can, keyOld)
	}
	return can
}

func noticeOf(status map[string]string, v KeyView) *Notice {
	n := Notice{Steps: []string{}}
	// The fingerprint of the key the notice speaks of.
	var of struct {
		Fingerprint string `json:"fingerprint"`
	}
	if !parse(status[noticeKey], &n.record) || !parse(status[noticeKey], &of) || n.Reason == "" || !providerName.MatchString(n.Provider) {
		return nil
	}
	if id := []rune(n.KeyIDEnd); len(id) > 4 {
		n.KeyIDEnd = string(id[len(id)-4:])
	}
	if n.Fields == nil {
		n.Fields = []string{}
	}
	a := acts[n.Reason]
	// A Sovereign that left a shared key keeps its notice; nothing is asked any
	// more. Where the key in use is not shared, the notice speaks of another one.
	left := n.Reason == "shared-key" && (v.ReplacedAt != "" || !v.Shared)
	n.TakesKey = a.takesKey && !left && fieldNames(n.Fields)
	old, ends := printsOf(status).Old, a.endsKey || a.asksUse
	n.EarlierKey = ends && of.Fingerprint != "" && of.Fingerprint != old
	// The end of a key is offered only where the notice names the old key itself:
	// every mark and every act of the owner speaks of that one.
	if ends && !v.Shared && v.ReplacedAt != "" && !n.EarlierKey {
		known := old != "" && of.Fingerprint == old
		n.MayDeleteOldKey, n.CanConfirmUnused, n.KeepOldKey = known && a.endsKey, known && a.asksUse, !known
		if n.CanConfirmUnused {
			n.Fingerprint = old
		}
	}
	return &n
}

// keepOld takes back every offer to end the old key.
func (v *KeyView) keepOld() {
	v.Notice.MayDeleteOldKey, v.Notice.CanConfirmUnused, v.Notice.KeepOldKey = false, false, true
	v.Notice.Fingerprint = ""
}

func fieldNames(fields []string) bool {
	for _, f := range fields {
		if !fieldName.MatchString(f) {
			return false
		}
	}
	return len(fields) > 0
}

// show adds the addresses and the steps of the pack to the notice.
func (n *Notice) show(p Pages) {
	n.AccessKeysURL, n.SignInURL = httpsAddress(p.AccessKeys), httpsAddress(p.SignIn)
	for _, s := range p.Steps {
		if s = strings.TrimSpace(s); s != "" {
			n.Steps = append(n.Steps, s)
		}
	}
}

// httpsAddress answers the address when a browser may be sent there, else "".
func httpsAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || r == '\\' }) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return u.String()
}

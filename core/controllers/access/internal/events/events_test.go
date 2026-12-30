package events

import (
	"testing"
	"time"
)

func TestSource(t *testing.T) {
	if got, err := Source("t1.omani.works", "region-a"); err != nil || got != "access-controller/t1.omani.works/region-a" {
		t.Fatalf("Source: %q %v", got, err)
	}
	for _, c := range [][2]string{{"", "region-a"}, {"t1.omani.works", ""}} {
		if _, err := Source(c[0], c[1]); err == nil {
			t.Errorf("Source(%q, %q) gives no error", c[0], c[1])
		}
	}
}

// The envelope of each subject: its type, source, no Organization, and the
// data keys of contract C3, with the approvers a list even when empty.
func TestEnvelope(t *testing.T) {
	at := time.Date(2026, 11, 20, 18, 0, 0, 0, time.FixedZone("Muscat", 4*3600))
	for subject, c := range map[string]struct {
		data any
		want string
	}{
		SubjectGrantActivated: {GrantActivated{Namespace: "acme", Grant: "g", Target: "shell", Subject: "jane.roe@example.org",
			Reason: "Investigate failed settlement batch 4417", NotBefore: Time(at), NotAfter: Time(at.Add(time.Hour)), Approvers: []string{}},
			`{"namespace":"acme","grant":"g","target":"shell","subject":"jane.roe@example.org","account":"","reason":"Investigate failed settlement batch 4417",` +
				`"ticket":"","notBefore":"2026-11-20T14:00:00Z","notAfter":"2026-11-20T15:00:00Z","approvers":[]}`},
		SubjectGrantEnded: {GrantEnded{Namespace: "acme", Grant: "g", Subject: "jane.roe@example.org", Reason: ReasonExpired},
			`{"namespace":"acme","grant":"g","subject":"jane.roe@example.org","reason":"expired"}`},
		SubjectSessionOpened: {SessionOpened{OpeningID: "01J", Namespace: "acme", Target: "shell", Kind: "pod", Subject: "jane.roe@example.org",
			ClientAddress: "203.0.113.24", BreakGlass: true, NotAfter: Time(at)},
			`{"openingID":"01J","namespace":"acme","target":"shell","kind":"pod","grant":"","subject":"jane.roe@example.org","account":"",` +
				`"clientAddress":"203.0.113.24","breakGlass":true,"notAfter":"2026-11-20T14:00:00Z"}`},
		SubjectSessionClosed: {SessionClosed{OpeningID: "01J", SessionUID: "u", Namespace: "acme", Session: "s-1", Subject: "jane.roe@example.org",
			EndedAt: Time(at), EndReason: "idle"},
			`{"openingID":"01J","sessionUID":"u","namespace":"acme","session":"s-1","subject":"jane.roe@example.org","startedAt":"",` +
				`"endedAt":"2026-11-20T14:00:00Z","endReason":"idle","manifestSHA256":""}`},
		SubjectRecordingSealed: {RecordingSealed{OpeningID: "01J", SessionUID: "u", Namespace: "acme", Session: "s-1", Prefix: "org/acme/2026/11/20/u/",
			ManifestSHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", Signature: "vault:v1:AAAA", SealedAt: Time(at),
			RetainUntil: Time(at.AddDate(0, 0, 365))},
			`{"openingID":"01J","sessionUID":"u","namespace":"acme","session":"s-1","prefix":"org/acme/2026/11/20/u/",` +
				`"manifestSHA256":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08","signature":"vault:v1:AAAA",` +
				`"sealedAt":"2026-11-20T14:00:00Z","retainUntil":"2027-11-20T14:00:00Z"}`},
		SubjectRecordingRemoved: {RecordingRemoved{SessionUID: "u", Namespace: "acme", Session: "s-1", Prefix: "org/acme/2026/11/20/u/",
			RetainUntil: Time(at), RemovedAt: Time(at.AddDate(0, 0, 1)), RemovedBy: "access-controller", Reason: "keeping-time-ended"},
			`{"sessionUID":"u","namespace":"acme","session":"s-1","prefix":"org/acme/2026/11/20/u/","retainUntil":"2026-11-20T14:00:00Z",` +
				`"removedAt":"2026-11-21T14:00:00Z","removedBy":"access-controller","reason":"keeping-time-ended"}`},
		SubjectRecordingReplayed: {RecordingReplayed{SessionUID: "u", Namespace: "acme", Session: "s-1", Prefix: "org/acme/2026/11/20/u/",
			Stream: "screen-0", By: "omar.said@example.org", ClientAddress: "203.0.113.24", Live: true},
			`{"sessionUID":"u","namespace":"acme","session":"s-1","prefix":"org/acme/2026/11/20/u/","stream":"screen-0",` +
				`"by":"omar.said@example.org","clientAddress":"203.0.113.24","live":true}`},
		SubjectSessionFinding: {SessionFinding{SessionUID: "u", Namespace: "acme", Session: "s-1", Subject: "jane.roe@example.org",
			Finding: Finding{ID: "history-wiped-42", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 42, Clock: "session",
				Evidence: "keys", Source: "rule", Action: "hold", Excerpt: "history -c"}},
			`{"sessionUID":"u","namespace":"acme","session":"s-1","subject":"jane.roe@example.org","finding":{"id":"history-wiped-42",` +
				`"ruleId":"history-wiped","severity":"medium","offsetSeconds":42,"clock":"session","evidence":"keys","source":"rule",` +
				`"action":"hold","excerpt":"history -c"}}`},
		SubjectFindingDisposed: {FindingDisposed{SessionUID: "u", Namespace: "acme", Session: "s-1", FindingID: "history-wiped-42",
			By: "omar.said@example.org", Decision: "confirmed"},
			`{"sessionUID":"u","namespace":"acme","session":"s-1","findingId":"history-wiped-42","by":"omar.said@example.org","decision":"confirmed"}`},
		SubjectBreakGlassUsed: {BreakGlassUsed{OpeningID: "01J", Namespace: "acme", Target: "shell", Subject: "jane.roe@example.org",
			Reason: "the database is down", ClientAddress: "203.0.113.24"},
			`{"openingID":"01J","namespace":"acme","target":"shell","subject":"jane.roe@example.org","reason":"the database is down","clientAddress":"203.0.113.24"}`},
	} {
		ce, err := Envelope(subject, "access-controller/t1.omani.works/region-a", c.data)
		if err != nil {
			t.Fatalf("%s: %v", subject, err)
		}
		if ce.Type != "io.openova."+subject || ce.Source != "access-controller/t1.omani.works/region-a" || ce.Subject != "" || len(ce.ID) != 26 {
			t.Errorf("%s: envelope %+v", subject, ce)
		}
		if string(ce.Data) != c.want {
			t.Errorf("%s: data\n got %s\nwant %s", subject, ce.Data, c.want)
		}
	}
}

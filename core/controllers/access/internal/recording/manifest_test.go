package recording_test

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
)

// The signed form: keys sorted at every level, two-space indent, a closing
// newline, "<", ">" and "&" as they are, and the empty lists as [].
func TestManifestBytes(t *testing.T) {
	m := recording.Manifest{Schema: recording.Schema, SessionUID: "u", Namespace: "acme", Organization: "acme", Session: "s-1",
		Target: recording.Target{Name: "shell", Kind: "pod", DisplayName: "Shell <prod> & co"}, Grant: "g",
		Approvals: []recording.Approval{{By: "ann@example.org", At: "2026-11-20T13:00:00Z"}}, Subject: "jane.roe@example.org",
		CredentialID: "7f", ClientAddress: "203.0.113.24", StartedAt: "2026-11-20T14:00:00Z", EndedAt: "2026-11-20T15:00:00Z",
		EndReason: "user", Controls: recording.Controls{ClipboardPaste: true}, ReviewerGroups: []string{"sovereign-admins"},
		RetainUntil: "2027-11-20T15:00:00Z", Sovereign: "t1.omani.works", Region: "region-a",
		Streams: []recording.Stream{{Name: "typescript-0", Format: "typescript", Chunks: 2, Bytes: 11, Chain: "a5df"}}}
	got, err := m.Bytes()
	want := `{
  "account": "",
  "approvals": [
    {
      "at": "2026-11-20T13:00:00Z",
      "by": "ann@example.org"
    }
  ],
  "breakGlassReason": "",
  "clientAddress": "203.0.113.24",
  "controls": {
    "clipboardCopy": false,
    "clipboardPaste": true,
    "keystrokes": false
  },
  "createdAt": "",
  "credentialID": "7f",
  "endReason": "user",
  "endedAt": "2026-11-20T15:00:00Z",
  "grant": "g",
  "keyVersion": 0,
  "namespace": "acme",
  "organization": "acme",
  "region": "region-a",
  "retainUntil": "2027-11-20T15:00:00Z",
  "reviewerGroups": [
    "sovereign-admins"
  ],
  "schema": "openova.io/access-recording/v1",
  "session": "s-1",
  "sessionUID": "u",
  "sovereign": "t1.omani.works",
  "startedAt": "2026-11-20T14:00:00Z",
  "streams": [
    {
      "bytes": 11,
      "chain": "a5df",
      "chunks": 2,
      "format": "typescript",
      "name": "typescript-0"
    }
  ],
  "subject": "jane.roe@example.org",
  "target": {
    "displayName": "Shell <prod> & co",
    "kind": "pod",
    "name": "shell"
  }
}
`
	if err != nil || string(got) != want {
		t.Fatalf("Bytes: %v\n got %s\nwant %s", err, got, want)
	}
	empty, err := recording.Manifest{BreakGlassReason: "the database is down"}.Bytes()
	for _, line := range []string{`  "approvals": [],`, `  "reviewerGroups": [],`, `  "streams": [],`, `  "breakGlassReason": "the database is down",`, `  "grant": "",`} {
		if err != nil || !strings.Contains(string(empty), "\n"+line+"\n") {
			t.Errorf("an empty manifest has no line %q: %v\n%s", line, err, empty)
		}
	}
}

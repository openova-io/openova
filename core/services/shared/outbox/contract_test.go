package outbox

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
)

// The published interface and its stored examples, from this package's folder.
const (
	contractFile   = "../../../../docs/contracts/C3-event-subjects.yaml"
	examplesFolder = "../../../../docs/contracts/C3-examples"
)

var contractLine = regexp.MustCompile(`^\s*- \{subject: ([a-z0-9_.]+), envelope: ([a-z]+),`)

// contractEnvelopes reads the envelope of every subject the contract registers.
func contractEnvelopes(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open(contractFile)
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	defer func() { _ = f.Close() }()
	out := map[string]string{}
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		if m := contractLine.FindStringSubmatch(lines.Text()); m != nil {
			out[m[1]] = m[2]
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	return out
}

// TestOutboxEnvelopeMatchesC3: the relay writes each subject in the envelope
// the contract registers for it, byte for byte the stored example the readers'
// tests read, and there is an example for every subject of the outbox.
func TestOutboxEnvelopeMatchesC3(t *testing.T) {
	contract := contractEnvelopes(t)
	words := map[form]string{formCloudEvents: "cloudevents", formLegacy: "legacy"}

	files, err := filepath.Glob(filepath.Join(examplesFolder, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]bool{}
	for _, file := range files {
		subject := strings.TrimSuffix(filepath.Base(file), ".json")
		stored[subject] = true
		if _, ok := forms[subject]; !ok {
			t.Errorf("%s is no subject of the outbox", file)
		}
	}

	for subject, f := range forms {
		t.Run(subject, func(t *testing.T) {
			if got, want := words[f], contract[subject]; got != want {
				t.Errorf("the outbox writes %q, the contract registers %q", got, want)
			}
			if !stored[subject] {
				t.Fatalf("no stored example in %s", examplesFolder)
			}
			raw, err := os.ReadFile(filepath.Join(examplesFolder, subject+".json")) // #nosec G304 -- a stored example of this repository
			if err != nil {
				t.Fatal(err)
			}
			var want bytes.Buffer
			if err := json.Compact(&want, raw); err != nil {
				t.Fatalf("the example is no JSON: %v", err)
			}

			row, source := rowOf(t, f, subject, raw)
			got, err := encode(row, source)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if !bytes.Equal(got, want.Bytes()) {
				t.Errorf("the relay does not write the stored example\n got %s\nwant %s", got, want.Bytes())
			}
		})
	}
}

// rowOf takes an example apart into the row that produces it. A legacy example
// is read through the type every reader decodes into, and must be exactly what
// that type writes: the readers see no difference between the direct publisher
// and the outbox.
func rowOf(t *testing.T, f form, subject string, raw []byte) (Event, string) {
	t.Helper()
	if f == formLegacy {
		var e events.Event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			t.Fatal(err)
		}
		if again, err := json.Marshal(&e); err != nil || !bytes.Equal(again, compact.Bytes()) {
			t.Errorf("the direct publisher would write %s (%v)", again, err)
		}
		if e.Type != strings.TrimPrefix(subject, "catalyst.") {
			t.Errorf("type %q does not belong to %s", e.Type, subject)
		}
		return Event{ID: e.ID, Subject: subject, CESubject: e.TenantID, Payload: e.Data, CreatedAt: e.Timestamp}, e.Source
	}
	var e struct {
		ID      string          `json:"id"`
		Source  string          `json:"source"`
		Subject string          `json:"subject"`
		Time    time.Time       `json:"time"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	return Event{ID: e.ID, Subject: subject, CESubject: e.Subject, Payload: e.Data, CreatedAt: e.Time}, e.Source
}

// TestEncodeRefuses: a row that has no envelope is never sent in another one.
func TestEncodeRefuses(t *testing.T) {
	for name, row := range map[string]Event{
		"a subject the outbox does not know":      {ID: "1", Subject: "catalyst.tenant.updated", CESubject: "org", Payload: json.RawMessage(`{}`)},
		"an Organization event without its owner": {ID: "1", Subject: "catalyst.tenant.created", Payload: json.RawMessage(`{}`)},
		"a payload that is not JSON":              {ID: "1", Subject: "catalyst.tenant.created", CESubject: "org", Payload: json.RawMessage(`{`)},
	} {
		if body, err := encode(row, "test"); err == nil {
			t.Errorf("%s: encoded as %s", name, body)
		}
	}
}
